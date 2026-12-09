// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"io"
	"os"
	"sync"
	"time"
)

// streamPair is two ends of an in-memory Stream, for testing a move without a network, as the phone's
// SetupStreamPair. Each direction is buffered: a write returns once its octets are queued.
func streamPair() (*pairEnd, *pairEnd) {
	one, other := newPipe(), newPipe()
	return &pairEnd{in: one, out: other}, &pairEnd{in: other, out: one}
}

// pipe is one direction: what was written and not yet read, with the reader's and writer's deadlines. It keeps no
// clock: a deadline passes only when the test runs it out (runOutReads, runOutWrites), and a new deadline set after
// that is a fresh one.
type pipe struct {
	mu               sync.Mutex
	buf              []byte
	read             int
	closed           bool
	stalled          bool
	readDeadline     time.Time
	writeDeadline    time.Time
	readRanOut       bool
	writeRanOut      bool
	readers, writers int
	wake             chan struct{}
}

func newPipe() *pipe { return &pipe{wake: make(chan struct{})} }

// signal wakes every waiter; the caller holds mu.
func (p *pipe) signal() {
	close(p.wake)
	p.wake = make(chan struct{})
}

// wait waits for a change, counted in waiters while it does; false once the deadline has been run out. The caller
// holds mu, which wait gives up while it waits and takes again.
func (p *pipe) wait(deadline time.Time, ranOut bool, waiters *int) bool {
	if !deadline.IsZero() && ranOut {
		return false
	}
	wake := p.wake
	*waiters++
	p.mu.Unlock()
	<-wake
	p.mu.Lock()
	*waiters--
	return true
}

func (p *pipe) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.signal()
}

// pairEnd is one end. Close cuts the stream both ways: what was already sent can still be read, then a read ends
// with io.EOF.
type pairEnd struct {
	in, out *pipe
}

func (e *pairEnd) Read(b []byte) (int, error) {
	p := e.in
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if len(p.buf) > 0 && len(b) > 0 {
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			p.read += n
			p.signal()
			return n, nil
		}
		if p.closed {
			return 0, io.EOF
		}
		if !p.wait(p.readDeadline, p.readRanOut, &p.readers) {
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (e *pairEnd) Write(b []byte) (int, error) {
	p := e.out
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.stalled && !p.closed {
		if !p.wait(p.writeDeadline, p.writeRanOut, &p.writers) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.buf = append(p.buf, b...)
	p.signal()
	return len(b), nil
}

func (e *pairEnd) Close() error {
	e.in.close()
	e.out.close()
	return nil
}

func (e *pairEnd) SetReadDeadline(t time.Time) error {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.readDeadline, e.in.readRanOut = t, false
	e.in.signal()
	return nil
}

func (e *pairEnd) SetWriteDeadline(t time.Time) error {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	e.out.writeDeadline, e.out.writeRanOut = t, false
	e.out.signal()
	return nil
}

// runOutReads runs this end's read deadline out, as if its time had passed: a read waiting with one ends.
func (e *pairEnd) runOutReads() {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.readRanOut = true
	e.in.signal()
}

// runOutWrites runs this end's write deadline out: a write waiting with one ends.
func (e *pairEnd) runOutWrites() {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	e.out.writeRanOut = true
	e.out.signal()
}

// readWaiting is whether a read on this end waits for octets, and whether it has a deadline.
func (e *pairEnd) readWaiting() (waiting, timed bool) {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	return e.in.readers > 0, !e.in.readDeadline.IsZero()
}

// writeWaiting is whether a write on this end waits for the other to read, and whether it has a deadline.
func (e *pairEnd) writeWaiting() (waiting, timed bool) {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	return e.out.writers > 0, !e.out.writeDeadline.IsZero()
}

// bytesRead is how many octets this end's reads have returned.
func (e *pairEnd) bytesRead() int {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	return e.in.read
}

// stopReading stops this end reading, as a peer that hangs would: a write to it waits until the stream is closed
// or its deadline is run out.
func (e *pairEnd) stopReading() {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.stalled = true
	e.in.signal()
}

// slowLink holds a large write until the test lets it go, as a slow network would, so a small write after it could
// overtake it: held says a large write is held, and go on lets it go.
type slowLink struct {
	*pairEnd
	held chan struct{}
	goOn chan struct{}
}

func (s slowLink) Write(b []byte) (int, error) {
	if len(b) > 10_000 {
		s.held <- struct{}{}
		<-s.goOn
	}
	return s.pairEnd.Write(b)
}
