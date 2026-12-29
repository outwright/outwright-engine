// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/deflate"
)

const (
	chunk          = 64 << 10
	defaultTimeout = 30 * time.Second
)

// Options are a connection's settings.
type Options struct {
	// Timeout is how long one read, or one 64 KiB piece of a write, may wait; zero is 30 s.
	Timeout time.Duration
	// RootCAs is the trust for TLS; nil is the system's. Only tests set it.
	RootCAs *x509.CertPool
	// RunOut, once closed, runs out every read's own wait (Timeout) as if its time had passed,
	// that read and every one after it; a read bounded by a deadline instead is left alone. Only
	// tests set it, to run a wait out by hand.
	RunOut <-chan struct{}
	// Dial connects to address ("host:port") over network; nil is a net.Dialer's, which looks the
	// name up with the system's resolver. Only tests set it, to answer a name without asking one.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Clock is the clock the reads' and writes' deadlines are counted on; nil is time.Now. Only
	// tests set it, to move past a deadline by hand.
	Clock func() time.Time
	// Piece is the size of one piece a write is sent in, each with the timeout of its own; zero is
	// 64 KiB. Only tests set it, to cross a piece with little data.
	Piece int
}

// Conn is a connection read by lines and by counts. Reads take turns, and so do writes.
type Conn struct {
	host    string
	rootCAs *x509.CertPool
	timeout time.Duration
	// piece is the size a write is sent in.
	piece  int
	runOut <-chan struct{}

	rmu   sync.Mutex // reads take turns; StartTLS takes both
	wmu   sync.Mutex // writes take turns
	ncMu  sync.Mutex // guards nc, which StartTLS replaces while Close may read it
	nc    net.Conn
	buf   []byte
	start int

	closed atomic.Bool

	// now is the clock the reads' and writes' deadlines are counted on; nil is time.Now. Tests
	// set a fake clock that their fake connection keeps.
	now func() time.Time
	// reading is how many reads are under way, waiting for their turn or reading; tests wait on
	// it to know a read is in.
	reading atomic.Int32
}

// Open connects to an endpoint: TLS from the first byte, plain for STARTTLS to come, or plain
// to this computer only.
func Open(ctx context.Context, e Endpoint, o Options) (*Conn, error) {
	if e.Security == PlainLoopbackOnly && !e.IsLoopback() {
		return nil, ErrPlainRefused
	}
	if e.Host == "" || e.Port == 0 {
		return nil, errors.New("lineconn: no host or port")
	}
	if e.Security != TLS && e.Security != StartTLS && e.Security != PlainLoopbackOnly {
		return nil, errors.New("lineconn: no such security")
	}
	c := &Conn{host: e.dialHost(), rootCAs: o.RootCAs, timeout: o.Timeout, runOut: o.RunOut, piece: pieceOf(o), now: o.Clock}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	dial := o.Dial
	if dial == nil {
		d := net.Dialer{Timeout: c.timeout}
		dial = d.DialContext
	}
	nc, err := dial(ctx, "tcp", net.JoinHostPort(c.host, strconv.Itoa(int(e.Port))))
	if err != nil {
		return nil, translate(err)
	}
	c.nc = nc
	if e.Security == TLS {
		if err := c.handshake(ctx); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// pieceOf is the size of a write's pieces: o's, or 64 KiB.
func pieceOf(o Options) int {
	if o.Piece > 0 {
		return o.Piece
	}
	return chunk
}

// wrap is a connection over nc as it is, for tests of the reading.
func wrap(nc net.Conn, o Options) *Conn {
	c := &Conn{nc: nc, timeout: o.Timeout, runOut: o.RunOut, piece: pieceOf(o), now: o.Clock}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	return c
}

// ReadLine is one line without its CR LF; a bare LF also ends a line. maxBytes arriving without
// a line end is ErrLineTooLong. A zero deadline waits the timeout for each piece; otherwise the
// whole line must arrive by deadline, which bounds a server that drips bytes.
func (c *Conn) ReadLine(maxBytes int, deadline time.Time) ([]byte, error) {
	return c.ReadLineWithin(maxBytes, c.perRead(deadline), deadline)
}

// ReadLineWithin is ReadLine waiting at most perRead for each piece and, when deadline is not
// zero, giving up at it: whichever comes first.
func (c *Conn) ReadLineWithin(maxBytes int, perRead time.Duration, deadline time.Time) ([]byte, error) {
	c.reading.Add(1)
	defer c.reading.Add(-1)
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if c.closed.Load() {
		return nil, ErrClosed
	}
	scanned := c.start
	for {
		if i := bytes.IndexByte(c.buf[scanned:], '\n'); i >= 0 {
			end := scanned + i
			lineEnd := end
			if lineEnd > c.start && c.buf[lineEnd-1] == '\r' {
				lineEnd--
			}
			if lineEnd-c.start > maxBytes {
				return nil, ErrLineTooLong
			}
			line := bytes.Clone(c.buf[c.start:lineEnd])
			c.consume(end + 1)
			return line, nil
		}
		scanned = len(c.buf)
		if len(c.buf)-c.start > maxBytes {
			return nil, ErrLineTooLong
		}
		// Read no more than the line may still take, and its end.
		if err := c.fill(perRead, deadline, maxBytes-(len(c.buf)-c.start)+1); err != nil {
			return nil, err
		}
	}
}

// ReadFullWithin fills dst with the next len(dst) bytes, with ReadLineWithin's bounds: a read into
// room the caller made once (a literal of a size it bounded), with no copy grown on the way.
func (c *Conn) ReadFullWithin(dst []byte, perRead time.Duration, deadline time.Time) error {
	c.reading.Add(1)
	defer c.reading.Add(-1)
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if c.closed.Load() {
		return ErrClosed
	}
	for done := 0; done < len(dst); {
		if c.start == len(c.buf) {
			if err := c.fill(perRead, deadline, len(dst)-done); err != nil {
				return err
			}
		}
		n := copy(dst[done:], c.buf[c.start:])
		c.consume(c.start + n)
		done += n
	}
	return nil
}

// Write sends b in 64 KiB pieces, each with the timeout, so a large message is not held to one.
func (c *Conn) Write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	for len(b) > 0 {
		if c.closed.Load() {
			return ErrClosed
		}
		piece := b[:min(c.piece, len(b))]
		nc := c.conn()
		_ = nc.SetWriteDeadline(c.clock().Add(c.timeout))
		if _, err := nc.Write(piece); err != nil {
			return translate(err)
		}
		b = b[len(piece):]
	}
	return nil
}

// StartTLS switches the connection to TLS. It is refused, and the connection closed, when the
// server sent anything not yet read: bytes from before the handshake are never read as if they
// came after it.
func (c *Conn) StartTLS() error {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return ErrClosed
	}
	if c.start != len(c.buf) {
		c.buf, c.start = nil, 0
		_ = c.Close()
		return ErrDataBeforeTLS
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	return c.handshake(ctx)
}

// Compress compresses the connection both ways from here on (raw DEFLATE, RFC 4978's
// COMPRESS=DEFLATE), called once the command's OK was read. What the server sent after that OK and
// was read with it is the start of the compressed stream (RFC 4978 › 3: compression starts right
// after the OK): it is inflated first. Bytes read that are no compressed stream (the server wrote
// plain text after its OK) are refused, and the connection closed: they were sent before
// compression began, and are never read as either. Reads keep their limits and timeouts, counted
// on the inflated bytes.
func (c *Conn) Compress() error {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return ErrClosed
	}
	read := c.buf[c.start:]
	if !inflates(read) {
		c.buf, c.start = nil, 0
		_ = c.Close()
		return ErrDataBeforeCompress
	}
	c.ncMu.Lock()
	c.nc = deflate.WrapAfter(c.nc, read)
	c.ncMu.Unlock()
	c.buf, c.start = nil, 0
	return nil
}

// inflateCheck bounds what inflates checks of bytes read: a compressed stream's start inflates to
// far more than it takes.
const inflateCheck = 1 << 20

// inflates is whether b is the start of a raw DEFLATE stream (nothing read is none).
func inflates(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	_, err := io.Copy(io.Discard, io.LimitReader(flate.NewReader(bytes.NewReader(b)), inflateCheck))
	return err == nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

func (c *Conn) handshake(ctx context.Context) error {
	raw := c.conn()
	tc := tls.Client(raw, &tls.Config{ServerName: c.host, RootCAs: c.rootCAs, MinVersion: tls.VersionTLS12})
	_ = tc.SetDeadline(time.Now().Add(c.timeout))
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		c.closed.Store(true)
		return translate(err)
	}
	_ = tc.SetDeadline(time.Time{})
	c.ncMu.Lock()
	c.nc = tc
	c.ncMu.Unlock()
	return nil
}

// Now is the connection's clock: what its deadlines are counted on.
func (c *Conn) Now() time.Time { return c.clock() }

func (c *Conn) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}

func (c *Conn) conn() net.Conn {
	c.ncMu.Lock()
	defer c.ncMu.Unlock()
	return c.nc
}

// Close closes the connection; a second call does nothing.
func (c *Conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.conn().Close()
}

// perRead is the wait for each piece a read without its own gets: the timeout, or none when the
// deadline bounds the read.
func (c *Conn) perRead(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return c.timeout
	}
	return 0
}

// fill reads at most want bytes (and at most 64 KiB) into the buffer's spare room.
func (c *Conn) fill(perRead time.Duration, deadline time.Time, want int) error {
	if c.closed.Load() {
		return ErrClosed
	}
	now := c.clock()
	var until time.Time
	if perRead > 0 {
		until = now.Add(perRead)
	}
	if !deadline.IsZero() {
		if !now.Before(deadline) {
			return ErrTimeout
		}
		if until.IsZero() || deadline.Before(until) {
			until = deadline
		}
	}
	want = min(max(want, 1), chunk)
	if cap(c.buf)-len(c.buf) < want {
		grown := make([]byte, len(c.buf), len(c.buf)+max(want, len(c.buf)/2))
		copy(grown, c.buf)
		c.buf = grown
	}
	nc := c.conn()
	_ = nc.SetReadDeadline(until)
	// read is closed when the read is done, watched when the watch on RunOut is: fill waits for
	// it, so the watch never sets a deadline on a read after this one.
	var read, watched chan struct{}
	if perRead > 0 && c.runOut != nil && (deadline.IsZero() || until.Before(deadline)) {
		select {
		case <-c.runOut:
			return ErrTimeout
		default:
		}
		read, watched = make(chan struct{}), make(chan struct{})
		go func() {
			defer close(watched)
			select {
			case <-c.runOut:
				_ = nc.SetReadDeadline(time.Now())
			case <-read:
			}
		}()
	}
	n, err := nc.Read(c.buf[len(c.buf) : len(c.buf)+want])
	if read != nil {
		close(read)
		<-watched
	}
	c.buf = c.buf[:len(c.buf)+n]
	if n > 0 || err == nil {
		return nil
	}
	if c.closed.Load() {
		return ErrClosed
	}
	return translate(err)
}

func (c *Conn) consume(upTo int) {
	c.start = upTo
	switch {
	case c.start == len(c.buf):
		c.buf, c.start = c.buf[:0], 0
	case c.start > chunk:
		c.buf = append(c.buf[:0], c.buf[c.start:]...)
		c.start = 0
	}
}
