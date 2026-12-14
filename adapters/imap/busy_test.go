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
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	skipping "github.com/outwright/outwright-engine/fakes/pauses"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// A server that asks to wait (RFC 5530 UNAVAILABLE, LIMIT, INUSE) is waited out by the client
// itself, and the command sent again.

// pauses is a retry.Waits whose timers the test fires by hand, on a clock it moves itself, and
// that keeps what it was told.
type pauses struct {
	waits  *retry.Waits
	timers *handTimers

	mu    sync.Mutex
	now   time.Time
	notes []retry.Note
}

func newPauses() *pauses {
	p := &pauses{timers: &handTimers{}, now: time.Unix(1e9, 0)}
	p.waits = &retry.Waits{
		After:  p.timers.afterFunc,
		Jitter: func(n int64) int64 { return n - 1 },
		Now:    func() time.Time { p.mu.Lock(); defer p.mu.Unlock(); return p.now },
		Noted:  func(n retry.Note) { p.mu.Lock(); p.notes = append(p.notes, n); p.mu.Unlock() },
	}
	return p
}

// runOut moves the clock past tm's wait and fires it.
func (p *pauses) runOut(tm *handTimer) {
	p.mu.Lock()
	p.now = p.now.Add(tm.d)
	p.mu.Unlock()
	tm.fire()
}

func (p *pauses) noted() []retry.Note {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.notes)
}

func (p *pauses) started() int {
	p.timers.mu.Lock()
	defer p.timers.mu.Unlock()
	return len(p.timers.armed)
}

// pausedFor waits for the next timer of d; a call that returns (done closes) first fails the test.
func (p *pauses) pausedFor(t *testing.T, d time.Duration, done <-chan struct{}) *handTimer {
	t.Helper()
	var found *handTimer
	returned := false
	wait.Until(t, fmt.Sprintf("a wait of %v", d), func() bool {
		p.timers.mu.Lock()
		defer p.timers.mu.Unlock()
		for _, tm := range p.timers.armed {
			if tm.d == d && !tm.taken && !tm.isStopped() {
				tm.taken, found = true, tm
				return true
			}
		}
		select {
		case <-done:
			returned = true
			return true
		default:
			return false
		}
	})
	if returned {
		t.Fatalf("the call returned before waiting %v", d)
	}
	return found
}

// pausedConnect connects to s with the pauses p.
func pausedConnect(t *testing.T, s *imapserver.Server, p *pauses) *Client {
	t.Helper()
	tm := defaultTiming()
	tm.waits = p.waits
	c, err := connectWith(bg, endpointOf(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, tm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endClient(t, c) })
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	return c
}

// served is the commands s served whose verb is verb.
func served(s *imapserver.Server, verb string) []string {
	var out []string
	for _, cmd := range s.ServedCommands() {
		if ws := strings.Fields(cmd); len(ws) > 1 && (ws[1] == verb || len(ws) > 2 && ws[1] == "UID" && ws[2] == verb) {
			out = append(out, cmd)
		}
	}
	return out
}

func tagsOf(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		out = append(out, strings.Fields(c)[0])
	}
	return out
}

// A SELECT answered NO [UNAVAILABLE] twice is sent again after 1 s and then 2 s, each time with a
// fresh tag, and answers as the server's OK says; the log is told the command and its code alone.
func TestACommandAskedToWaitIsSentAgainAfterTheWait(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(message("one"), "INBOX")
	p := newPauses()
	c := pausedConnect(t, s, p)
	s.AskToWait("SELECT", "UNAVAILABLE", 2)
	done := make(chan struct{})
	var status FolderStatus
	var err error
	go func() { defer close(done); status, err = c.Select(bg, "INBOX") }()
	p.runOut(p.pausedFor(t, time.Second, done))
	p.runOut(p.pausedFor(t, 2*time.Second, done))
	wait.Recv(t, "the SELECT to return", done)
	if err != nil || status.Exists != 1 {
		t.Fatalf("select: %+v, %v", status, err)
	}
	tags := tagsOf(served(s, "SELECT"))
	if len(tags) != 3 || len(slices.Compact(slices.Clone(tags))) != 3 {
		t.Fatalf("SELECTs sent %v, want three with their own tags", tags)
	}
	want := []retry.Note{{Protocol: "imap", Server: serverName(endpointOf(s, lineconn.PlainLoopbackOnly)), Command: "SELECT", Code: "UNAVAILABLE", Pause: time.Second}}
	want = append(want, retry.Note{Protocol: "imap", Server: want[0].Server, Command: "SELECT", Code: "UNAVAILABLE", Pause: 2 * time.Second})
	if got := p.noted(); !slices.Equal(got, want) {
		t.Fatalf("noted %+v, want %+v", got, want)
	}
}

// A UID FETCH asked to wait is told to the log as UID FETCH, without its set or items.
func TestACommandIsNotedByItsVerbAlone(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver(message("one"), "INBOX")
	p := newPauses()
	c := pausedConnect(t, s, p)
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	s.AskToWait("FETCH", "INUSE", 1)
	done := make(chan struct{})
	var err error
	go func() { defer close(done); _, err = c.Body(bg, uid) }()
	p.runOut(p.pausedFor(t, time.Second, done))
	wait.Recv(t, "the fetch to return", done)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.noted(); len(got) != 1 || got[0].Command != "UID FETCH" || got[0].Code != "INUSE" {
		t.Fatalf("noted %+v", got)
	}
}

// A NO with a code that refuses the command (a full mailbox, an alert, a call for the admin, a
// bug in the server) is returned at once: nothing is waited for or sent again.
func TestARefusalIsNotWaitedFor(t *testing.T) {
	for _, code := range []string{"OVERQUOTA", "ALERT", "CONTACTADMIN", "SERVERBUG"} {
		s := imapserver.Start(t, imapserver.Options{})
		p := newPauses()
		c := pausedConnect(t, s, p)
		s.AskToWait("SELECT", code, 1)
		_, err := c.Select(bg, "INBOX")
		var e *Error
		if !errors.As(err, &e) || e.Code != code {
			t.Fatalf("%s: %v", code, err)
		}
		if n := len(served(s, "SELECT")); n != 1 || p.started() != 0 || len(p.noted()) != 0 {
			t.Fatalf("%s: %d SELECTs, %d waits, noted %v", code, n, p.started(), p.noted())
		}
	}
}

// A context that ends while the server's pause is waited out ends the call with its error, and
// nothing more is sent.
func TestAContextThatEndsDuringTheWaitEndsTheCall(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	p := newPauses()
	c := pausedConnect(t, s, p)
	s.AskToWait("SELECT", "LIMIT", 5)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	var err error
	go func() { defer close(done); _, err = c.Select(ctx, "INBOX") }()
	p.pausedFor(t, time.Second, done)
	cancel()
	wait.Recv(t, "the SELECT to end with its context", done)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if n := len(served(s, "SELECT")); n != 1 {
		t.Fatalf("%d SELECTs sent", n)
	}
}

// A call that ends while it waits out the server's pause sent nothing then, so the connection is
// kept: the next call goes on it, with no new connection made.
func TestAContextThatEndsDuringTheWaitKeepsTheConnection(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	p := newPauses()
	c := pausedConnect(t, s, p)
	s.AskToWait("SELECT", "UNAVAILABLE", 1)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = c.Select(ctx, "INBOX") }()
	p.pausedFor(t, time.Second, done)
	cancel()
	wait.Recv(t, "the SELECT to end with its context", done)
	next := make(chan struct{})
	var err error
	go func() { defer close(next); _, err = c.Select(bg, "INBOX") }()
	p.runOut(p.pausedFor(t, time.Second, next))
	wait.Recv(t, "the next SELECT", next)
	if err != nil {
		t.Fatalf("the next call on the connection: %v", err)
	}
}

// A streamed fetch of bodies asked to wait before any answer is sent again after the wait, and
// hands over every body.
func TestAStreamedFetchAskedToWaitIsSentAgain(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uids := []uint32{s.Deliver(message("one"), "INBOX"), s.Deliver(message("two"), "INBOX")}
	p := newPauses()
	c := pausedConnect(t, s, p)
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	s.AskToWait("FETCH", "LIMIT", 1)
	done := make(chan struct{})
	var got []uint32
	var err error
	go func() {
		defer close(done)
		err = c.FetchBodies(bg, uids, func(uid uint32, _ []byte) error { got = append(got, uid); return nil })
	}()
	p.runOut(p.pausedFor(t, time.Second, done))
	wait.Recv(t, "the fetch to return", done)
	if err != nil || !slices.Equal(got, uids) {
		t.Fatalf("handed %v, %v", got, err)
	}
	if n := len(served(s, "FETCH")); n != 2 {
		t.Fatalf("%d UID FETCHes sent, want 2", n)
	}
}

// A streamed fetch that has handed over an answer is not sent again when it ends asking to wait:
// the error is returned as it was.
func TestAStreamedFetchThatAnsweredIsNotSentAgain(t *testing.T) {
	var fetches atomic.Int32
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		if strings.Contains(line, "UID FETCH") {
			fetches.Add(1)
			return []string{"* 1 FETCH (UID 1 BODY[] {5}\r\nhello)", tag + " NO [UNAVAILABLE] Try again later"}
		}
		return []string{tag + " OK done"}
	})
	p := newPauses()
	tm := quick()
	tm.waits = p.waits
	c := scriptedClient(t, e, tm)
	err := c.FetchBodies(bg, []uint32{1, 2}, func(uint32, []byte) error { return nil })
	if kindOf(err) != KindUnavailable || fetches.Load() != 1 || p.started() != 0 {
		t.Fatalf("%v after %d fetches, %d waits", err, fetches.Load(), p.started())
	}
}

// A server that turns the connection away at its greeting (* BYE [UNAVAILABLE]) is dialled again
// after the wait.
func TestAGreetingAskingToWaitIsDialledAgain(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.ByeAtGreeting("UNAVAILABLE", 2)
	p := newPauses()
	tm := defaultTiming()
	tm.waits = p.waits
	done := make(chan struct{})
	var c *Client
	var err error
	go func() {
		defer close(done)
		c, err = connectWith(bg, endpointOf(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, tm)
	}()
	p.runOut(p.pausedFor(t, time.Second, done))
	p.runOut(p.pausedFor(t, 2*time.Second, done))
	wait.Recv(t, "the connect to return", done)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endClient(t, c) })
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	if n := len(s.SessionStarts()); n != 3 {
		t.Fatalf("%d connections, want 3", n)
	}
}

// Every connection to a server waits out the pause one of them was asked for: the second sends
// nothing until it is over.
func TestConnectionsToAServerShareItsPause(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	p := newPauses()
	first, second := pausedConnect(t, s, p), pausedConnect(t, s, p)
	s.AskToWait("SELECT", "UNAVAILABLE", 1)
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	var firstErr, secondErr error
	go func() { defer close(firstDone); _, firstErr = first.Select(bg, "INBOX") }()
	firstWait := p.pausedFor(t, time.Second, firstDone)
	go func() { defer close(secondDone); _, secondErr = second.Select(bg, "INBOX") }()
	secondWait := p.pausedFor(t, time.Second, secondDone)
	if n := len(served(s, "SELECT")); n != 1 {
		t.Fatalf("%d SELECTs sent during the pause, want 1", n)
	}
	p.runOut(firstWait)
	secondWait.fire()
	wait.Recv(t, "the first SELECT", firstDone)
	wait.Recv(t, "the second SELECT", secondDone)
	if firstErr != nil || secondErr != nil {
		t.Fatalf("after the pause: %v, %v", firstErr, secondErr)
	}
	if n := len(served(s, "SELECT")); n != 3 {
		t.Fatalf("%d SELECTs sent, want 3", n)
	}
}

// A server that keeps asking to wait is asked retry.Tries times again, then its NO is the caller's:
// a limit that lasts is not waited out for ever.
func TestAServerThatKeepsAskingToWaitIsAnsweredAfterTheLastTry(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(message("one"), "INBOX")
	p := newPauses()
	p.waits = skipping.Skipped()
	c := pausedConnect(t, s, p)
	s.AskToWait("SELECT", "LIMIT", retry.Tries+5)
	_, err := c.Select(bg, "INBOX")
	var e *Error
	if !errors.As(err, &e) || e.Code != "LIMIT" {
		t.Fatalf("the select a server kept refusing: %v", err)
	}
	if n := len(served(s, "SELECT")); n != retry.Tries+1 {
		t.Errorf("the server was asked %d times, want %d", n, retry.Tries+1)
	}
}
