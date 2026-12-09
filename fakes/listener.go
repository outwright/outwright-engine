// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"crypto/tls"
	"net"
	"sync"
	"testing"
)

// Options is how a fake listens: TLS from the first byte when TLS is set, else plain, which a
// handler can upgrade with Conn.StartTLS.
type Options struct {
	TLS *tls.Config
}

// Listener is a fake server's TCP listener on 127.0.0.1 and a port the system chooses. Each
// connection is handed to the handler on a goroutine of its own; the test's end closes it all.
type Listener struct {
	l    net.Listener
	wg   sync.WaitGroup
	mu   sync.Mutex
	open map[net.Conn]struct{}
	once sync.Once
}

// Listen starts a fake listener for the length of the test.
func Listen(t testing.TB, o Options, handle func(c *Conn)) *Listener {
	t.Helper()
	nl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if o.TLS != nil {
		nl = tls.NewListener(nl, o.TLS)
	}
	l := &Listener{l: nl, open: map[net.Conn]struct{}{}}
	l.wg.Go(func() {
		for {
			nc, err := nl.Accept()
			if err != nil {
				return
			}
			l.track(nc, true)
			l.wg.Go(func() {
				defer l.track(nc, false)
				c := newConn(nc)
				defer c.Close()
				handle(c)
			})
		}
	})
	t.Cleanup(l.Close)
	return l
}

func (l *Listener) track(nc net.Conn, add bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if add {
		l.open[nc] = struct{}{}
	} else {
		delete(l.open, nc)
	}
}

// Close stops listening, closes every open connection and waits for their handlers; the test's
// end does it too, and a second call does nothing.
func (l *Listener) Close() {
	l.once.Do(func() {
		_ = l.l.Close()
		l.mu.Lock()
		for nc := range l.open {
			_ = nc.Close()
		}
		l.mu.Unlock()
		l.wg.Wait()
	})
}

// Host is the address the fake listens on.
func (l *Listener) Host() string { return "127.0.0.1" }

// Port is the port the system chose.
func (l *Listener) Port() uint16 {
	if a, ok := l.l.Addr().(*net.TCPAddr); ok {
		return uint16(a.Port)
	}
	return 0
}
