// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// open is a connection to l, closed with the test.
func open(t *testing.T, l *fakes.Listener, sec Security, o Options) *Conn {
	t.Helper()
	c, err := Open(wait.Context(t), Endpoint{Host: l.Host(), Port: l.Port(), Security: sec}, o)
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

func echo(c *fakes.Conn) {
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		_ = c.WriteLine("> " + line)
	}
}

// gate is what a fake server's handler waits on for the test's step; a test opens it with
// t.Cleanup(g.open) after its listener, so a handler still waiting is let go before the
// listener's cleanup waits for it.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }

// wait parks until the gate opens, or the test's one-minute guard.
func (g *gate) wait() {
	select {
	case <-g.ch:
	case <-wait.Timeout():
	}
}
func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

// socket is a fake connection on a fake clock: it sends data one byte each step, takes a write
// each wstep, and gives up a read or a write at the deadline set on it, as a socket does, with the
// clock moved to it. A read past the data is the end of the connection.
type socket struct {
	now                   time.Time
	step, wstep           time.Duration
	data                  []byte
	readDue, writeDue     time.Time
	writes, writeDeadline int
	biggest               int
}

func (s *socket) clock() time.Time { return s.now }

func (s *socket) Read(b []byte) (int, error) {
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
	s.writes++
	s.biggest = max(s.biggest, len(b))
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
	o.Clock = s.clock
	return wrap(s, o)
}
