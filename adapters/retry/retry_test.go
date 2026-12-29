// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package retry

import (
	"context"
	"errors"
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

// TestRetryPauses is the back-off and the pauses of servers told in a row, on a clock and timers
// the test moves by hand.
func TestRetryPauses(t *testing.T) {
	start := time.Unix(1e9, 0)
	if !t.Run("a server is waited for longer each time, up to half a minute, and an answer starts it over", func(t *testing.T) {
		c := &clock{now: start}
		w := &Waits{Jitter: top, Now: c.read}
		var waits []time.Duration
		for range 7 {
			d := w.Busy("imap", "imap.example.org:993", "FETCH", "UNAVAILABLE", 0)
			waits = append(waits, d)
			c.add(d)
		}
		if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}; !slices.Equal(waits, want) {
			t.Fatalf("waited %v, want %v", waits, want)
		}
		w.Answered("imap.example.org:993")
		if got := w.Busy("imap", "imap.example.org:993", "FETCH", "UNAVAILABLE", 0); got != time.Second {
			t.Fatalf("after an answer waited %v, want 1s", got)
		}
	}) {
		return
	}

	if !t.Run("asks during a pause are one ask", func(t *testing.T) {
		c := &clock{now: start}
		w := &Waits{Jitter: top, Now: c.read}
		first := w.Busy("http", "graph.example.org:443", "GET", "429", 0)
		for range 3 {
			if got := w.Busy("http", "graph.example.org:443", "GET", "429", 0); got != first {
				t.Fatalf("an ask in the same round waited %v, the first %v", got, first)
			}
		}
		c.add(first)
		if got := w.Busy("http", "graph.example.org:443", "GET", "429", 0); got != 2*time.Second {
			t.Fatalf("the round after a burst waited %v, want 2s", got)
		}
	}) {
		return
	}

	if !t.Run("a pause that is over is forgotten", func(t *testing.T) {
		c := &clock{now: start}
		w := &Waits{Jitter: top, Now: c.read}
		for i := range 6 {
			w.Busy("http", fmt.Sprintf("graph.example.org:443#%d", i), "GET", "429", 0)
		}
		c.add(time.Second)
		for i := range 3 {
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
	}) {
		return
	}

	if !t.Run("a wait is between half of the back-off and all of it, a Retry-After is followed, and servers are paused apart", func(t *testing.T) {
		w := &Waits{Jitter: func(int64) int64 { return 0 }, Now: (&clock{now: start}).read}
		if got := w.Busy("imap", "s", "FETCH", "UNAVAILABLE", 0); got != 500*time.Millisecond {
			t.Fatalf("waited %v, want 500ms", got)
		}
		w = &Waits{Jitter: top, Now: (&clock{now: start}).read}
		if got := w.Busy("imap", "a", "GET", "429", 45*time.Second); got != 45*time.Second {
			t.Fatalf("waited %v, want 45s", got)
		}
		if got := w.Busy("imap", "a", "GET", "429", time.Millisecond); got != time.Second {
			t.Fatalf("waited %v, want 1s", got)
		}
		if got := w.Busy("imap", "b", "FETCH", "UNAVAILABLE", 0); got != time.Second {
			t.Fatalf("another server waited %v, want 1s", got)
		}
	}) {
		return
	}

	if !t.Run("every connection waits out its server's pause", func(t *testing.T) {
		c := &clock{now: start}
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
		if err := wait.Recv(t, "the ended wait", done); !errors.Is(err, context.Canceled) {
			t.Fatalf("an ended wait: %v", err)
		}
		c.add(time.Second)
		first.does()
		second.does()
		if err := wait.Recv(t, "the other wait", done); err != nil {
			t.Fatalf("a wait run out: %v", err)
		}
		if err := w.Wait(context.Background(), "other"); err != nil {
			t.Fatalf("a server with no pause: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a server that asked to wait is paced, further apart by round and closer as it answers", func(t *testing.T) {
		c := &clock{now: start}
		var waited []time.Duration
		w := &Waits{Jitter: top, Now: c.read, After: func(d time.Duration, f func()) func() bool {
			waited = append(waited, d)
			f()
			return func() bool { return false }
		}}
		// paces is what two paced requests in a row wait, the clock standing still between them.
		paces := func() []time.Duration {
			waited = nil
			for range 2 {
				if err := w.Pace(context.Background(), "s"); err != nil {
					t.Fatal(err)
				}
			}
			c.add(time.Hour / 2)
			return waited
		}
		if got := paces(); len(got) != 0 {
			t.Fatalf("a server that never asked was paced: %v", got)
		}
		w.Busy("jmap", "s", "GET", "429", 0)
		c.add(time.Second)
		// A request that ends while it waits for its place gives it back.
		if err := w.Pace(context.Background(), "s"); err != nil {
			t.Fatal(err)
		}
		ended, cancel := context.WithCancel(context.Background())
		fires := w.After
		w.After = func(time.Duration, func()) func() bool { cancel(); return func() bool { return true } }
		if err := w.Pace(ended, "s"); !errors.Is(err, context.Canceled) {
			t.Fatalf("an ended wait for a place: %v", err)
		}
		w.After, waited = fires, nil
		if err := w.Pace(context.Background(), "s"); err != nil || !slices.Equal(waited, []time.Duration{firstGap}) {
			t.Fatalf("after a place given up waited %v, %v, want %v", waited, err, firstGap)
		}
		c.add(time.Second)
		if got := paces(); !slices.Equal(got, []time.Duration{firstGap}) {
			t.Fatalf("after an ask waited %v, want %v", got, firstGap)
		}
		w.Busy("jmap", "s", "GET", "429", 0)
		c.add(time.Minute)
		if got := paces(); !slices.Equal(got, []time.Duration{2 * firstGap}) {
			t.Fatalf("after a second round waited %v, want %v", got, 2*firstGap)
		}
		for range calm {
			w.Answered("s")
		}
		if got := paces(); !slices.Equal(got, []time.Duration{firstGap}) {
			t.Fatalf("after %d answers waited %v, want %v", calm, got, firstGap)
		}
		for range calm {
			w.Answered("s")
		}
		if got := paces(); len(got) != 0 {
			t.Fatalf("after calm answers still paced: %v", got)
		}
	}) {
		return
	}

	t.Run("the log hook and its notes", func(t *testing.T) {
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
			t.Error("the hook undone was told again")
		}
		// A note names the account the call was made for, and a giving up is noted as such.
		var notes []Note
		n := &Waits{Jitter: top, Now: (&clock{now: start}).read, Noted: func(n Note) { notes = append(notes, n) }}
		ctx := WithAccount(context.Background(), "a1")
		n.BusyIn(ctx, "imap", "s", "FETCH", "UNAVAILABLE", 0)
		n.GaveUp(ctx, "imap", "s", "FETCH", "UNAVAILABLE")
		if len(notes) != 2 || notes[0].Account != "a1" || notes[0].GaveUp || notes[1].Account != "a1" || !notes[1].GaveUp ||
			notes[1].Command != "FETCH" || notes[1].Code != "UNAVAILABLE" {
			t.Fatalf("noted %+v", notes)
		}
	})
}
