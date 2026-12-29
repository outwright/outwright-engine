// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

// Stream is the link a move runs over: an ordered, reliable byte stream to the other device, with
// deadlines. A net.Conn is one.
type Stream interface {
	io.ReadWriteCloser
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
}

// Listener is the device that shows the code, listening for the one device that scans it. Its
// caller advertises Port under the code's service (platform.Neighbours, DNS-SD).
type Listener struct {
	ln   net.Listener
	port int
	once sync.Once
	// quiet is how long a connection may stay silent before it is dropped: QuietFor.
	quiet time.Duration
	// after makes the timers of the code's life and of a connection's silence: time.After. A
	// test sets it to run them out by hand.
	after func(time.Duration) <-chan time.Time
}

// QuietFor is how long a connection to the showing device may stay silent before Accept drops it.
// The device that scanned the code speaks first, at once, so only a probe stays silent this long.
const QuietFor = 10 * time.Second

// maxSilent is how many silent connections Accept waits on at once; at the cap the oldest is
// dropped to make room for the new one, so whoever holds that many open never shuts the device that
// scanned the code out.
const maxSilent = 16

// Listen listens on address: "" for every interface on a port of the system's choosing, or
// "127.0.0.1:0" for loopback only, as tests do.
func Listen(address string) (*Listener, error) {
	if address == "" {
		address = ":0"
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, ErrConnectionLost
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, ErrConnectionLost
	}
	return &Listener{ln: ln, port: addr.Port, quiet: QuietFor, after: time.After}, nil
}

// TimeWith has after make the listener's timers (the code's life, a connection's silence) in place
// of time.After: a test runs them out by hand.
func (l *Listener) TimeWith(after func(time.Duration) <-chan time.Time) { l.after = after }

// Port is the port it listens on.
func (l *Listener) Port() int { return l.port }

// Accept is the one device that connected and spoke: the first connection to send anything. A
// connection that closes, or stays silent for QuietFor, before sending a byte is dropped and Accept
// goes on listening: the other device looking the service up, or a port scan, does not take the
// code. At most maxSilent wait at once, the oldest dropped for a new one. Which connection spoke
// first is not checked here; the handshake does that. A connection that spoke by the time the code
// runs out is taken. The stream counts its handshake time from when it connected (Connect), so
// the silence before its first octet is not added to it. It is ErrTimedOut when none spoke within
// the code's life, and ErrConnectionLost when the listener was
// stopped, the system ended it or ctx ended first. Either way the listener is spent, and every other
// connection closed.
func (l *Listener) Accept(ctx context.Context, within time.Duration) (Stream, error) {
	defer l.Stop()
	done := make(chan struct{})
	defer close(done)
	expired := make(chan struct{})
	runsOut := l.after(within)
	go func() {
		select {
		case <-runsOut:
			close(expired)
			l.Stop()
		case <-done:
		}
	}()
	stop := context.AfterFunc(ctx, l.Stop)
	defer stop()

	accepted := make(chan net.Conn)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			conn, err := l.ln.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- conn:
			case <-done:
				_ = conn.Close()
				return
			}
		}
	}()
	spoke := make(chan *primed)
	dropped := make(chan net.Conn)
	// silent is every connection waiting for its first octet, oldest first.
	var silent []net.Conn
	forget := func(conn net.Conn) bool {
		for i, c := range silent {
			if c == conn {
				silent = append(silent[:i], silent[i+1:]...)
				return true
			}
		}
		return false
	}
	defer func() {
		for _, conn := range silent {
			_ = conn.Close()
		}
	}()
	for {
		select {
		case conn := <-accepted:
			if len(silent) >= maxSilent {
				_ = silent[0].Close()
				silent = silent[1:]
			}
			silent = append(silent, conn)
			go l.firstWord(conn, spoke, dropped, done)
		case conn := <-dropped:
			forget(conn)
		case p := <-spoke:
			// One dropped for room may have spoken as it was closed: it is gone.
			if forget(p.Conn) {
				return p, nil
			}
		case <-ended:
			select {
			case <-expired:
				// A connection that spoke as the code ran out still wins over the timeout.
				for {
					select {
					case p := <-spoke:
						if forget(p.Conn) {
							return p, nil
						}
						continue
					default:
					}
					return nil, ErrTimedOut
				}
			default:
				return nil, ErrConnectionLost
			}
		}
	}
}

// firstWord waits for conn's first byte, at most l.quiet: a connection that sends one is handed to
// spoke with it, any other is closed and handed to dropped. When done ends first, conn is closed.
func (l *Listener) firstWord(conn net.Conn, spoke chan<- *primed, dropped chan<- net.Conn, done <-chan struct{}) {
	began := time.Now()
	var first [1]byte
	quiet := l.after(l.quiet)
	read, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-quiet:
			_ = conn.SetReadDeadline(time.Now())
		case <-read:
		}
	}()
	n, _ := io.ReadFull(conn, first[:])
	close(read)
	<-watched
	if n == 1 && conn.SetReadDeadline(time.Time{}) == nil {
		select {
		case spoke <- &primed{Conn: conn, first: first[0], held: true, began: began}:
			return
		case <-done:
		}
	}
	_ = conn.Close()
	select {
	case dropped <- conn:
	case <-done:
	}
}

// primed is a connection whose first byte was read to see that it speaks, and is read again first.
type primed struct {
	net.Conn
	first byte
	held  bool
	began time.Time
}

// Began is when the connection was taken: its handshake's time counts from then.
func (p *primed) Began() time.Time { return p.began }

// begun is a stream that knows when it connected.
type begun interface{ Began() time.Time }

func (p *primed) Read(b []byte) (int, error) {
	if p.held && len(b) > 0 {
		p.held = false
		b[0] = p.first
		return 1, nil
	}
	return p.Conn.Read(b)
}

// Stop stops listening; an Accept waiting ends with ErrConnectionLost. A stream Accept already
// gave stays open.
func (l *Listener) Stop() {
	l.once.Do(func() { _ = l.ln.Close() })
}

// streamError is what a failed read or write on a stream means for a move.
func streamError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return ErrTimedOut
	}
	var e Error
	if errors.As(err, &e) {
		return e
	}
	return ErrConnectionLost
}

func hostPort(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }
