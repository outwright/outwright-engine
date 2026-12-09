// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

func open(t *testing.T, l *fakes.Listener, sec Security, o Options) *Conn {
	t.Helper()
	c, err := Open(context.Background(), Endpoint{Host: l.Host(), Port: l.Port(), Security: sec}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// drain reads and drops what the client sends until the connection closes: a server that keeps
// the connection open and never answers.
func drain(c *fakes.Conn) {
	for {
		if _, err := c.ReadLine(); err != nil {
			return
		}
	}
}

// gate is what a fake server's handler waits on for the test's step. A test opens it with
// t.Cleanup(g.open) after its listener, so a handler still waiting is let go before the
// listener's cleanup waits for it.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate() *gate  { return &gate{ch: make(chan struct{})} }
func (g *gate) wait() { <-g.ch }
func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

// socket is a fake connection on a fake clock: it sends data one byte each step (nothing at all
// when silent), takes a write each wstep, and gives up a read or a write at the deadline set on
// it, as a socket does, with the clock moved to it. A read past the data is the end of the
// connection.
type socket struct {
	now                   time.Time
	step, wstep           time.Duration
	data                  []byte
	silent                bool
	readDue, writeDue     time.Time
	writes, writeDeadline int
}

func (s *socket) clock() time.Time { return s.now }

func (s *socket) Read(b []byte) (int, error) {
	if s.silent {
		if s.readDue.IsZero() {
			return 0, io.EOF
		}
		s.now = s.readDue
		return 0, os.ErrDeadlineExceeded
	}
	if len(s.data) == 0 || len(b) == 0 {
		return 0, io.EOF
	}
	next := s.now.Add(s.step)
	if !s.readDue.IsZero() && next.After(s.readDue) {
		s.now = s.readDue
		return 0, os.ErrDeadlineExceeded
	}
	s.now = next
	b[0], s.data = s.data[0], s.data[1:]
	return 1, nil
}

func (s *socket) Write(b []byte) (int, error) {
	next := s.now.Add(s.wstep)
	if !s.writeDue.IsZero() && next.After(s.writeDue) {
		s.now = s.writeDue
		return 0, os.ErrDeadlineExceeded
	}
	s.now = next
	if len(b) > chunk {
		return 0, errors.New("a piece larger than a chunk")
	}
	s.writes++
	return len(b), nil
}

func (s *socket) SetReadDeadline(t time.Time) error  { s.readDue = t; return nil }
func (s *socket) SetWriteDeadline(t time.Time) error { s.writeDue = t; s.writeDeadline++; return nil }
func (s *socket) SetDeadline(t time.Time) error      { s.readDue, s.writeDue = t, t; return nil }
func (s *socket) Close() error                       { return nil }
func (s *socket) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (s *socket) RemoteAddr() net.Addr               { return &net.TCPAddr{} }

// onSocket is a connection over a fake socket, its deadlines counted on the socket's clock.
func onSocket(s *socket, o Options) *Conn {
	c := wrap(s, o)
	c.now = s.clock
	return c
}

func echo(c *fakes.Conn) {
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		_ = c.WriteLine("> " + line)
	}
}

func TestPlainRefusedForRemoteHost(t *testing.T) {
	_, err := Open(context.Background(), Endpoint{Host: "mail.example.org", Port: 143, Security: PlainLoopbackOnly}, Options{})
	if !errors.Is(err, ErrPlainRefused) {
		t.Fatalf("got %v", err)
	}
}

// An address with a final dot is a name DNS is asked for, not a literal, so a plain connection
// never goes to it: a password could go in plain to whatever DNS answers.
func TestPlainRefusedForALoopbackAddressWithAFinalDot(t *testing.T) {
	for _, host := range []string{"127.0.0.1.", "[::1]."} {
		_, err := Open(context.Background(), Endpoint{Host: host, Port: 143, Security: PlainLoopbackOnly}, Options{})
		if !errors.Is(err, ErrPlainRefused) {
			t.Errorf("%s: %v", host, err)
		}
	}
}

// localhost with a final dot is dialed as localhost: a plain connection to it reaches this
// computer.
func TestLocalhostWithAFinalDotIsDialedAsLocalhost(t *testing.T) {
	if got := (Endpoint{Host: "LocalHost."}).dialHost(); got != "LocalHost" {
		t.Errorf("dialed %q", got)
	}
}

// A plain connection may go to any of 127.0.0.0/8 and ::1, however the host is written, and to
// nothing that only looks like it.
func TestLoopbackNames(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "::1": true, "[::1]": true, "LocalHost": true, "127.0.0.2": true,
		"127.0.0.1.": false, "LOCALHOST.": true, "127.example.org": false, "example.org": false} {
		if got := (Endpoint{Host: host}).IsLoopback(); got != want {
			t.Errorf("%s: %v", host, got)
		}
	}
}

func TestEndpointRoundTripsThroughJSON(t *testing.T) {
	e := Endpoint{Host: "imap.example.org", Port: 993, Security: TLS}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var back Endpoint
	if err := json.Unmarshal(b, &back); err != nil || back != e {
		t.Fatalf("%s → %+v %v", b, back, err)
	}
}

func TestReadsLinesAndExactBytes(t *testing.T) {
	c := open(t, fakes.Listen(t, fakes.Options{}, echo), PlainLoopbackOnly, Options{})
	if err := c.Write([]byte("hello\r\nworld\r\n")); err != nil {
		t.Fatal(err)
	}
	if l, err := c.ReadLine(1<<20, time.Time{}); err != nil || string(l) != "> hello" {
		t.Fatalf("got %q %v", l, err)
	}
	b := make([]byte, 3)
	if err := c.ReadFullWithin(b, wait.Limit, time.Time{}); err != nil || string(b) != "> w" {
		t.Fatalf("got %q %v", b, err)
	}
	if l, err := c.ReadLine(1<<20, time.Time{}); err != nil || string(l) != "orld" {
		t.Fatalf("got %q %v", l, err)
	}
}

func TestBareLFEndsALine(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) { _ = c.Write([]byte("one\ntwo\r\n")) })
	c := open(t, l, PlainLoopbackOnly, Options{})
	for _, want := range []string{"one", "two"} {
		if got, err := c.ReadLine(1<<20, time.Time{}); err != nil || string(got) != want {
			t.Fatalf("got %q %v", got, err)
		}
	}
}

func TestRefusesOverlongLine(t *testing.T) {
	c := open(t, fakes.Listen(t, fakes.Options{}, echo), PlainLoopbackOnly, Options{})
	_ = c.Write([]byte(strings.Repeat("x", 5000) + "\r\n"))
	if _, err := c.ReadLine(1000, time.Time{}); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("got %v", err)
	}
}

func TestReadLineStopsAtMaxBytesWithoutALineEnd(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_ = c.Write([]byte(strings.Repeat("x", 2<<20)))
		drain(c)
	})
	c := open(t, l, PlainLoopbackOnly, Options{})
	if _, err := c.ReadLine(1<<20, time.Time{}); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("got %v", err)
	}
}

func TestReportsClosedConnection(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {})
	c := open(t, l, PlainLoopbackOnly, Options{})
	if _, err := c.ReadLine(1<<20, time.Time{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

// A large write goes in pieces, each with a timeout of its own: eight megabytes at a piece each
// 100 ms take far longer than the 700 ms one piece may.
func TestLargeWriteIsSentInPiecesEachWithItsOwnTimeout(t *testing.T) {
	const total = 8 << 20
	s := &socket{now: time.Unix(1_000_000, 0), wstep: 100 * time.Millisecond}
	c := onSocket(s, Options{Timeout: 700 * time.Millisecond})
	if err := c.Write(make([]byte, total)); err != nil {
		t.Fatalf("after %d pieces: %v", s.writes, err)
	}
	if s.writes != total/chunk || s.writeDeadline != s.writes {
		t.Fatalf("%d pieces, %d deadlines", s.writes, s.writeDeadline)
	}
}

// A deadline bounds the whole line: a server that drips a byte each 50 ms, never long enough for a
// read's own wait, is given up at the line's deadline.
func TestDeadlineEndsADrippingLine(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	s := &socket{now: start, step: 50 * time.Millisecond, data: []byte(strings.Repeat("x", 100))}
	c := onSocket(s, Options{})
	if _, err := c.ReadLine(1<<20, start.Add(300*time.Millisecond)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if took := s.now.Sub(start); took > 300*time.Millisecond {
		t.Fatalf("took %v", took)
	}
}

// A read under way is counted from its call until it returns, its turn included.
func TestAReadUnderWayIsCounted(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, drain)
	c := open(t, l, PlainLoopbackOnly, Options{})
	done := make(chan error, 1)
	go func() {
		_, err := c.ReadLine(1<<20, time.Time{})
		done <- err
	}()
	wait.Until(t, "the read is counted", func() bool { return c.reading.Load() == 1 })
	l.Close()
	wait.Recv(t, "the read ends with its connection", done)
	if n := c.reading.Load(); n != 0 {
		t.Fatalf("%d reads counted after the read returned", n)
	}
}

// RunOut, closed, runs out a read waiting with its own wait, and every one after; a read bounded
// by a deadline is left alone.
func TestRunOutEndsAReadsOwnWaitNotADeadline(t *testing.T) {
	later := newGate()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		later.wait()
		_ = c.WriteLine("one")
		drain(c)
	})
	t.Cleanup(later.open)
	runOut := make(chan struct{})
	c := open(t, l, PlainLoopbackOnly, Options{Timeout: 2 * wait.Limit, RunOut: runOut})
	read := make(chan error, 1)
	go func() {
		_, err := c.ReadLine(1<<20, time.Time{})
		read <- err
	}()
	wait.Until(t, "the read waits", func() bool { return c.reading.Load() == 1 })
	close(runOut)
	if err := wait.Recv(t, "the read runs out", read); !errors.Is(err, ErrTimeout) {
		t.Fatalf("a read with its own wait: %v", err)
	}
	later.open()
	if got, err := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); err != nil || string(got) != "one" {
		t.Fatalf("a read by a deadline: %q %v", got, err)
	}
}

func TestTwoReadsAtOnceEachGetAWholeLine(t *testing.T) {
	more := newGate()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_ = c.Write([]byte("abc"))
		more.wait()
		_ = c.Write([]byte("def\r\nghi\r\n"))
		_ = c.Write([]byte("jkl\r\n"))
		drain(c)
	})
	t.Cleanup(more.open)
	c := open(t, l, PlainLoopbackOnly, Options{})
	var wg sync.WaitGroup
	lines := make([]string, 2)
	for i := range 2 {
		wg.Go(func() {
			b, err := c.ReadLine(1<<20, time.Time{})
			if err != nil {
				t.Error(err)
			}
			lines[i] = string(b)
		})
	}
	// Both reads are in, one holding its turn with the line begun, before the rest of it comes.
	wait.Until(t, "both reads under way", func() bool { return c.reading.Load() == 2 })
	more.open()
	wait.Returns(t, "both reads return", wg.Wait)
	ok := map[string]bool{"abcdef": true, "ghi": true, "jkl": true}
	if lines[0] == lines[1] || !ok[lines[0]] || !ok[lines[1]] {
		t.Fatalf("got %q", lines)
	}
}

func TestWriteAfterCloseIsClosed(t *testing.T) {
	c := open(t, fakes.Listen(t, fakes.Options{}, echo), PlainLoopbackOnly, Options{})
	_ = c.Close()
	if err := c.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

// A line too long is refused with no more held than maxBytes and one read's worth.
func TestALongLineHoldsNoMoreThanItsLimit(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_ = c.Write([]byte(strings.Repeat("x", 1<<20)))
		drain(c)
	})
	c := open(t, l, PlainLoopbackOnly, Options{})
	if _, err := c.ReadLine(100, time.Time{}); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("got %v", err)
	}
	if len(c.buf) > 101 {
		t.Fatalf("%d bytes held for a limit of 100", len(c.buf))
	}
}

func TestWriteAndCloseDuringStartTLSAreSafe(t *testing.T) {
	ca := fakes.NewCA(t)
	cfg := ca.ServerConfig(t)
	handshake := newGate()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		handshake.wait()
		if c.StartTLS(cfg) == nil {
			drain(c)
		}
	})
	t.Cleanup(handshake.open)
	c := open(t, l, StartTLS, Options{RootCAs: ca.Pool(), Timeout: wait.Limit})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.StartTLS()
	}()
	// The handshake holds the writes' turn while it waits for the server: a write now is one
	// during STARTTLS.
	wait.Until(t, "STARTTLS holds the writes' turn", func() bool {
		if c.wmu.TryLock() {
			c.wmu.Unlock()
			return false
		}
		return true
	})
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		_ = c.Write([]byte("x\r\n"))
	}()
	handshake.open()
	wait.Recv(t, "STARTTLS returns", done)
	wait.Recv(t, "the write returns", wrote)
	_ = c.Close()
}

func TestOpenHonoursItsContextDuringTheHandshake(t *testing.T) {
	accepted := make(chan struct{}, 1)
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		accepted <- struct{}{}
		drain(c) // never speaks TLS
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		// The handshake's own timeout outlasts the wait: only the context can end it in time.
		c, err := Open(ctx, Endpoint{Host: l.Host(), Port: l.Port(), Security: TLS}, Options{Timeout: 2 * wait.Limit})
		if err == nil {
			_ = c.Close()
		}
		opened <- err
	}()
	wait.Recv(t, "the connection is accepted", accepted)
	cancel()
	if err := wait.Recv(t, "Open returns once its context ends", opened); err == nil {
		t.Fatal("a handshake that never happened succeeded")
	}
}

// A read with both a wait per piece and a deadline gives up at whichever comes first.
func TestReadLineWithinStopsAtTheShorterOfItsBounds(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	s := &socket{now: start, step: 50 * time.Millisecond, data: []byte(strings.Repeat("x", 100))}
	c := onSocket(s, Options{})
	if _, err := c.ReadLineWithin(1<<20, time.Second, start.Add(300*time.Millisecond)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("a drip past its deadline: %v", err)
	}
	if took := s.now.Sub(start); took > 300*time.Millisecond {
		t.Fatalf("took %v", took)
	}
	s = &socket{now: start, silent: true}
	c = onSocket(s, Options{})
	if err := c.ReadFullWithin(make([]byte, 5), 200*time.Millisecond, start.Add(10*time.Second)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("a silent server: %v", err)
	}
	if took := s.now.Sub(start); took != 200*time.Millisecond {
		t.Fatalf("waited for the deadline, not the per-read wait: %v", took)
	}
}
