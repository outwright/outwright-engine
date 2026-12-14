// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package retry

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// timers are timers the test runs out by hand.
type timers struct {
	mu      sync.Mutex
	started []timer
}

type timer struct {
	wait time.Duration
	does func()
}

func (t *timers) start(d time.Duration, f func()) func() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.started = append(t.started, timer{wait: d, does: f})
	return func() bool { return true }
}

func (t *timers) next(tb testing.TB) timer {
	tb.Helper()
	var got timer
	wait.Until(tb, "a timer", func() bool {
		t.mu.Lock()
		defer t.mu.Unlock()
		if len(t.started) == 0 {
			return false
		}
		got, t.started = t.started[0], t.started[1:]
		return true
	})
	return got
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) read() time.Time     { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

func top(n int64) int64 { return n - 1 }

// A server asking to wait without saying how long is waited for 1 s, doubled for each ask in a row
// up to 30 s; an answer that is no ask starts it over.
func TestAServerIsWaitedForLongerEachTimeUpToHalfAMinute(t *testing.T) {
	c := &clock{now: time.Unix(1e9, 0)}
	w := &Waits{Jitter: top, Now: c.read}
	var waits []time.Duration
	for range 7 {
		wait := w.Busy("imap", "imap.example.org:993", "FETCH", "UNAVAILABLE", 0)
		waits = append(waits, wait)
		c.add(wait)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	if !slices.Equal(waits, want) {
		t.Fatalf("waited %v, want %v", waits, want)
	}
	w.Answered("imap.example.org:993")
	if got := w.Busy("imap", "imap.example.org:993", "FETCH", "UNAVAILABLE", 0); got != time.Second {
		t.Fatalf("after an answer waited %v, want 1s", got)
	}
}

// Asks that come while the server's pause runs (several requests at once all refused) are one ask:
// each waits as the first did, and the backoff grows by round, not by how many connections were
// refused in it.
func TestAsksDuringAPauseDoNotGrowTheBackoff(t *testing.T) {
	c := &clock{now: time.Unix(1e9, 0)}
	w := &Waits{Jitter: top, Now: c.read}
	first := w.Busy("http", "graph.example.org:443", "GET", "429", 0)
	for range 7 {
		if got := w.Busy("http", "graph.example.org:443", "GET", "429", 0); got != first {
			t.Fatalf("an ask in the same round waited %v, the first %v", got, first)
		}
	}
	c.add(first)
	if got := w.Busy("http", "graph.example.org:443", "GET", "429", 0); got != 2*time.Second {
		t.Fatalf("the round after a burst waited %v, want 2s", got)
	}
}

// A server's pause is forgotten once it is over and the server answered, or an hour after it ended
// unanswered (a credential since renewed): the pauses kept do not grow with every account and token
// a long-running daemon ever saw throttled.
func TestPausesOverAreForgotten(t *testing.T) {
	c := &clock{now: time.Unix(1e9, 0)}
	w := &Waits{Jitter: top, Now: c.read}
	for i := range 100 {
		w.Busy("http", fmt.Sprintf("graph.example.org:443#%d", i), "GET", "429", 0)
	}
	c.add(time.Second)
	for i := range 50 {
		w.Answered(fmt.Sprintf("graph.example.org:443#%d", i))
	}
	c.add(farthest + time.Second)
	w.Busy("http", "imap.example.org:993", "FETCH", "UNAVAILABLE", 0)
	w.mu.Lock()
	kept := len(w.servers)
	w.mu.Unlock()
	if kept != 1 {
		t.Fatalf("%d pauses kept, want only the one running", kept)
	}
}

// Each wait is a random point between half of the backoff and all of it, so clients a server
// stopped at once do not all come back at once.
func TestAWaitIsBetweenHalfAndAllOfTheBackoff(t *testing.T) {
	w := &Waits{Jitter: func(int64) int64 { return 0 }, Now: (&clock{now: time.Unix(1e9, 0)}).read}
	if got := w.Busy("imap", "s", "FETCH", "UNAVAILABLE", 0); got != 500*time.Millisecond {
		t.Fatalf("waited %v, want 500ms", got)
	}
}

// The server's own Retry-After is followed as it is, at least a second; one server's pause holds
// no other server up.
func TestARetryAfterIsFollowedAndServersArePausedApart(t *testing.T) {
	w := &Waits{Jitter: top, Now: (&clock{now: time.Unix(1e9, 0)}).read}
	if got := w.Busy("imap", "a", "GET", "429", 45*time.Second); got != 45*time.Second {
		t.Fatalf("waited %v, want 45s", got)
	}
	if got := w.Busy("imap", "a", "GET", "429", time.Millisecond); got != time.Second {
		t.Fatalf("waited %v, want 1s", got)
	}
	if got := w.Busy("imap", "b", "FETCH", "UNAVAILABLE", 0); got != time.Second {
		t.Fatalf("another server waited %v, want 1s", got)
	}
}

// Every connection to a paused server waits until the pause is over, and goes on then; one whose
// context ends first stops with its error.
func TestEveryConnectionWaitsOutTheServersPause(t *testing.T) {
	c := &clock{now: time.Unix(1e9, 0)}
	ts := &timers{}
	var notes []Note
	w := &Waits{Jitter: top, Now: c.read, After: ts.start, Noted: func(n Note) { notes = append(notes, n) }}
	w.Busy("imap", "s", "FETCH", "UNAVAILABLE", 0)
	if len(notes) != 1 || notes[0] != (Note{Protocol: "imap", Server: "s", Command: "FETCH", Code: "UNAVAILABLE", Pause: time.Second}) {
		t.Fatalf("noted %+v", notes)
	}
	done := make(chan error, 2)
	go func() { done <- w.Wait(context.Background(), "s") }()
	ended, cancel := context.WithCancel(context.Background())
	go func() { done <- w.Wait(ended, "s") }()
	first, second := ts.next(t), ts.next(t)
	if first.wait != time.Second || second.wait != time.Second {
		t.Fatalf("timers %v and %v, want 1s", first.wait, second.wait)
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("an ended wait: %v", err)
	}
	c.add(time.Second)
	first.does()
	second.does()
	if err := <-done; err != nil {
		t.Fatalf("a wait run out: %v", err)
	}
	if err := w.Wait(context.Background(), "other"); err != nil {
		t.Fatalf("a server with no pause: %v", err)
	}
}

// Undoing a log hook takes it away only while it is still the one set: a later one stays.
func TestUndoingALogHookLeavesALaterOne(t *testing.T) {
	w := &Waits{After: func(time.Duration, func()) func() bool { return func() bool { return true } }}
	var first, second int
	undoFirst := w.SetNoted(func(Note) { first++ })
	undoSecond := w.SetNoted(func(Note) { second++ })
	undoFirst()
	w.Busy("imap", "s", "SELECT", "UNAVAILABLE", 0)
	if first != 0 || second != 1 {
		t.Fatalf("told the first %d times and the second %d, want the second alone", first, second)
	}
	undoSecond()
	w.Busy("imap", "s", "SELECT", "UNAVAILABLE", 0)
	if second != 1 {
		t.Errorf("the hook undone was told again")
	}
}
