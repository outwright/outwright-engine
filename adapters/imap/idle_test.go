// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// The IDLE tests of Tests/OutwrightIMAPTests/ClientTests.swift and ScriptedServerTests.swift.

type idleResult struct {
	changed bool
	err     error
}

func idleIn(c *Client, ctx context.Context, timeout time.Duration) chan idleResult {
	out := make(chan idleResult, 1)
	go func() {
		changed, err := c.Idle(ctx, timeout)
		out <- idleResult{changed, err}
	}()
	return out
}

// The durations the IDLE tests give, each its own so a test can tell its timers apart; none is
// ever waited out.
const (
	idleTimeout = time.Hour
	silentRead  = 10 * time.Minute
)

// handTimers stands in for the IDLE's timers: none runs until the test fires it.
type handTimers struct {
	mu    sync.Mutex
	armed []*handTimer
}

type handTimer struct {
	d time.Duration
	f func()
	// taken: next has handed it to the test (under handTimers.mu).
	taken bool

	mu            sync.Mutex
	stopped, done bool
}

func (h *handTimers) afterFunc(d time.Duration, f func()) func() bool {
	tm := &handTimer{d: d, f: f}
	h.mu.Lock()
	h.armed = append(h.armed, tm)
	h.mu.Unlock()
	return tm.stop
}

func (tm *handTimer) stop() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	live := !tm.stopped && !tm.done
	tm.stopped = true
	return live
}

func (tm *handTimer) isStopped() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.stopped
}

// fire does the timer's work now, as its time running out would, unless it was stopped.
func (tm *handTimer) fire() {
	tm.mu.Lock()
	live := !tm.stopped && !tm.done
	tm.done = true
	tm.mu.Unlock()
	if live {
		tm.f()
	}
}

// next waits for the next timer of d, in the order they started, that is not stopped.
func (h *handTimers) next(t *testing.T, d time.Duration) *handTimer {
	t.Helper()
	var found *handTimer
	wait.Until(t, fmt.Sprintf("a timer of %v to start", d), func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, tm := range h.armed {
			if tm.d == d && !tm.taken && !tm.isStopped() {
				tm.taken, found = true, tm
				return true
			}
		}
		return false
	})
	return found
}

// handTimed is tm with timers the test fires by hand.
func handTimed(tm timing) (timing, *handTimers) {
	h := &handTimers{}
	tm.afterFunc = h.afterFunc
	return tm, h
}

// handTime gives c, not yet in use by another goroutine, timers the test fires by hand.
func handTime(c *Client) *handTimers {
	h := &handTimers{}
	c.timing.afterFunc = h.afterFunc
	return h
}

// opening is a gate a fake server waits at until the test opens it.
type opening struct {
	ch   chan struct{}
	once sync.Once
}

func newOpening() *opening { return &opening{ch: make(chan struct{})} }

func (o *opening) open() { o.once.Do(func() { close(o.ch) }) }

// signal tells the test, without waiting, that a fake server got somewhere.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func TestIdleReturnsTrueOnNewMail(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := inbox(t, s)
	h := handTime(c)
	go func() {
		s.WaitUntilIdling()
		s.Deliver(message("fresh"), "INBOX")
	}()
	if r := wait.Recv(t, "the IDLE to hear the new mail", idleIn(c, bg, 2*idleTimeout)); r.err != nil || !r.changed {
		t.Fatalf("got %+v", r)
	}
	quiet := idleIn(c, bg, idleTimeout)
	h.next(t, idleTimeout).fire()
	if r := wait.Recv(t, "the quiet IDLE to end at its timeout", quiet); r.err != nil || r.changed {
		t.Fatalf("quiet: %+v", r)
	}
	// The connection is still in step after both idles.
	if st, err := c.Select(bg, "INBOX"); err != nil || st.Exists != 1 {
		t.Fatalf("select %+v, %v", st, err)
	}
}

// The server never answers, and the IDLE's reads outlast the test's wait: only the Close ends it.
func TestCloseEndsAnIdleAtOnceWithoutWaitingForTheServer(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := inbox(t, s)
	handTime(c)
	idling := idleIn(c, bg, idleTimeout)
	s.WaitUntilIdling()
	s.StopAnswering()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if r := wait.Recv(t, "the closed IDLE to end", idling); r.err == nil {
		t.Fatal("the IDLE did not fail")
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestIdleEndsPromptlyWhenCancelled(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := inbox(t, s)
	h := handTime(c)
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	s.WaitUntilIdling()
	// The client has the `+` and idles: its refresh timer has started.
	h.next(t, idleTimeout)
	cancel()
	if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
		t.Fatalf("got %+v", r)
	}
	if st, err := c.Select(bg, "INBOX"); err != nil || st.Exists != 0 {
		t.Fatalf("select %+v, %v", st, err)
	}
}

func TestIdleEndsWhenItsContextEnds(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := inbox(t, s)
	h := handTime(c)
	ctx := newDeadlineContext()
	idling := idleIn(c, ctx, idleTimeout)
	s.WaitUntilIdling()
	// The client has the `+` and idles: its refresh timer has started.
	h.next(t, idleTimeout)
	ctx.end()
	if r := wait.Recv(t, "the IDLE to end with its context", idling); r.err != nil || r.changed {
		t.Fatalf("got %+v", r)
	}
	// DONE was sent: the server idles no more, and the next command is answered as its own.
	if n := s.IdlingSessions(); n != 0 {
		t.Fatalf("%d still idling", n)
	}
	if folders, err := c.ListFolders(bg); err != nil || len(folders) == 0 {
		t.Fatalf("list %v, %v", folders, err)
	}
}

func TestIdleCancelledWhileWaitingForItsTurnEndsAtOnce(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
	c := inbox(t, s)
	handTime(c)
	s.HoldFetches()
	var slowDone atomic.Bool
	slow := make(chan error, 1)
	go func() {
		_, err := c.Body(bg, uid)
		slowDone.Store(true)
		slow <- err
	}()
	wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	wait.Until(t, "the IDLE to wait for its turn", func() bool { return c.waitingForTurn() == 1 })
	cancel()
	if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
		t.Fatalf("got %+v", r)
	}
	// Ended while the command ahead of it still ran, not once it was done.
	if slowDone.Load() {
		t.Fatal("the IDLE ended only once the FETCH ahead of it was done")
	}
	s.ReleaseFetches()
	if err := wait.Recv(t, "the FETCH to end", slow); err != nil {
		t.Fatal(err)
	}
}

func TestPollingIdleEndsPromptlyWhenCancelled(t *testing.T) {
	tm, h := handTimed(quick())
	c := scriptedClient(t, scripted(t, []string{ready}, nil), tm)
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	h.next(t, idleTimeout)
	cancel()
	if r := wait.Recv(t, "the cancelled poll to end", idling); r.err != nil || r.changed {
		t.Fatalf("got %+v", r)
	}
}

func TestPollingIdleAsksWithNoop(t *testing.T) {
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		if strings.HasSuffix(line, " NOOP") {
			return []string{"* 4 EXISTS", tag + " OK noop"}
		}
		return []string{tag + " OK done"}
	})
	tm, h := handTimed(quick())
	c := scriptedClient(t, e, tm)
	idling := idleIn(c, bg, idleTimeout)
	h.next(t, idleTimeout).fire()
	if r := wait.Recv(t, "the poll to end", idling); r.err != nil || !r.changed {
		t.Fatalf("got %+v", r)
	}
}

// A cancel that comes before the server has started IDLE (no `+` yet) ends the wait once the
// grace for the `+` runs out, rather than waiting out the IDLE; the connection, out of step, is
// closed.
func TestIdleCancelledBeforeTheServerStartsItEndsAtOnce(t *testing.T) {
	idleSeen := make(chan struct{}, 1)
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "IDLE") {
			signal(idleSeen)
			return nil
		}
		if line == "DONE" {
			return nil
		}
		return []string{tag + " OK done"}
	})
	tm := defaultTiming()
	tm.perRead, tm.response = silentRead, silentRead
	tm, h := handTimed(tm)
	c := scriptedClient(t, e, tm)
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	wait.Recv(t, "the IDLE to reach the server", idleSeen)
	cancel()
	h.next(t, idleCancelGrace).fire()
	wait.Recv(t, "the cancelled IDLE to end", idling)
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

// A server that keeps talking but never ends the IDLE after DONE is given up on once the timeout
// and the grace after it have passed, however often it speaks: here they have passed as the IDLE
// starts, and the reads alone would wait past the test's limit.
func TestIdleHasADeadlineAsAWhole(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		if c.WriteLine("* OK [CAPABILITY IMAP4rev1 IDLE] Ready") != nil {
			return
		}
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			if !strings.Contains(line, "IDLE") {
				if c.WriteLine(tag+" OK done") != nil {
					return
				}
				continue
			}
			if c.WriteLine("+ idling") != nil {
				return
			}
			for c.WriteLine("* OK still here") == nil {
			}
			return
		}
	})
	tm := defaultTiming()
	tm.perRead, tm.response, tm.idleGrace = silentRead, silentRead, 0
	tm, _ = handTimed(tm)
	c := scriptedClient(t, lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, tm)
	r := wait.Recv(t, "the IDLE past its deadline to end", idleIn(c, bg, time.Nanosecond))
	if kindOf(r.err) != KindNet || !errors.Is(r.err, lineconn.ErrTimeout) {
		t.Fatalf("got %v", r.err)
	}
}

// What arrives during one IDLE is capped in total, as it is for any other command.
func TestResponsesDuringIdleAreCappedInTotal(t *testing.T) {
	filler := "* OK " + strings.Repeat("x", 1_000_000)
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "IDLE") {
			return append([]string{"+ idling"}, slices.Repeat([]string{filler}, 12)...)
		}
		if line == "DONE" {
			return nil
		}
		return []string{tag + " OK done"}
	})
	tm, _ := handTimed(quick())
	tm.commandTotal = 8 << 20
	c := scriptedClient(t, e, tm)
	if r := wait.Recv(t, "the IDLE over the cap to end", idleIn(c, bg, idleTimeout)); kindOf(r.err) != KindProtocolViolation {
		t.Fatalf("got %v", r.err)
	}
}

// changeThenSilence is a server that idles, says something changed, and never ends the IDLE.
func changeThenSilence(t *testing.T) lineconn.Endpoint {
	return scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "IDLE") {
			return []string{"+ idling", "* 1 EXISTS"}
		}
		if line == "DONE" {
			return nil
		}
		return []string{tag + " OK done"}
	})
}

// A cancel after DONE was sent, to a server that went silent, gives the answer its grace and
// then closes the connection rather than waiting out the IDLE's deadline or the wait for an
// answer to DONE.
func TestIdleCancelledAfterDoneToASilentServerEndsSoon(t *testing.T) {
	tm := defaultTiming()
	tm.perRead = silentRead
	tm, h := handTimed(tm)
	c := scriptedClient(t, changeThenSilence(t), tm)
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	// DONE has gone out for the change: its wait for an answer has started.
	h.next(t, silentRead)
	cancel()
	h.next(t, idleCancelGrace).fire()
	if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err == nil {
		t.Fatal("the IDLE given up on did not fail")
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

// The grace after a cancel before the server's `+` is for the `+`: once it has come and DONE is
// sent, the end of that grace closes nothing, and a server quick to end the IDLE keeps its
// connection.
func TestIdleCancelledBeforeASlowStartKeepsTheConnection(t *testing.T) {
	idleSeen, doneSeen := make(chan struct{}, 1), make(chan struct{}, 1)
	plus, ended := newOpening(), newOpening()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		if c.WriteLine("* OK [CAPABILITY IMAP4rev1 IDLE] Ready") != nil {
			return
		}
		idleTag := ""
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			answer := tag + " OK done"
			switch {
			case strings.Contains(line, "IDLE"):
				idleTag = tag
				signal(idleSeen)
				<-plus.ch
				answer = "+ idling"
			case line == "DONE":
				signal(doneSeen)
				<-ended.ch
				answer = idleTag + " OK idle done"
			}
			if c.WriteLine(answer) != nil {
				return
			}
		}
	})
	// Opened at the test's end before the listener closes, so no handler waits on.
	t.Cleanup(func() {
		plus.open()
		ended.open()
	})
	tm := defaultTiming()
	tm.perRead = silentRead
	tm, h := handTimed(tm)
	c := scriptedClient(t, lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, tm)
	ctx, cancel := context.WithCancel(bg)
	idling := idleIn(c, ctx, idleTimeout)
	wait.Recv(t, "the IDLE to reach the server", idleSeen)
	cancel()
	startGrace := h.next(t, idleCancelGrace)
	plus.open()
	wait.Recv(t, "DONE to follow the `+`", doneSeen)
	// The grace for the `+` runs out after the `+` came: nothing is closed.
	startGrace.fire()
	ended.open()
	if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
		t.Fatalf("got %+v", r)
	}
	if folders, err := c.ListFolders(bg); err != nil || len(folders) != 0 {
		t.Fatalf("list %v, %v", folders, err)
	}
}

// A server that goes silent after the client's own DONE (a change came) is given up on after the
// usual wait for an answer, not the IDLE's whole deadline.
func TestIdleDoneToASilentServerIsGivenUpOnSoon(t *testing.T) {
	tm := defaultTiming()
	tm.perRead = silentRead
	tm, h := handTimed(tm)
	c := scriptedClient(t, changeThenSilence(t), tm)
	idling := idleIn(c, bg, idleTimeout)
	h.next(t, silentRead).fire()
	if r := wait.Recv(t, "the IDLE given up on to end", idling); r.err == nil {
		t.Fatal("no error")
	}
}

func TestIdleEndsOnVanished(t *testing.T) {
	e := resyncScripted(t, "IDLE ENABLE QRESYNC CONDSTORE", func(tag, line string) []string {
		switch {
		case strings.HasSuffix(line, " IDLE"):
			return []string{"+ idling", "* VANISHED 5"}
		case strings.Contains(line, "ENABLE"):
			return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
		}
		return []string{tag + " OK done"}
	})
	tm, _ := handTimed(quick())
	c := scriptedClient(t, e, tm)
	if r := wait.Recv(t, "the IDLE to hear VANISHED", idleIn(c, bg, idleTimeout)); r.err != nil || !r.changed {
		t.Fatalf("got %+v", r)
	}
}
