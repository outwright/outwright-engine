// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package wait

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recorder is a testing.TB whose Fatalf records the failure and stops the goroutine, as the
// real one does, so a helper's failure can be observed without failing this test.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	fatals []string
}

func (r *recorder) Helper() {}

func (r *recorder) Fatalf(format string, args ...any) {
	r.mu.Lock()
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
	r.mu.Unlock()
	runtime.Goexit()
}

func (r *recorder) Cleanup(f func()) { r.TB.Cleanup(f) }

func (r *recorder) failures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.fatals...)
}

// run runs body against a recorder in its own goroutine and waits for it to end, by returning
// or by a recorded Fatalf.
func run(t *testing.T, body func(tb testing.TB)) *recorder {
	t.Helper()
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		body(r)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the helper never returned nor failed")
	}
	return r
}

// shortLimit sets Limit for one test.
func shortLimit(t *testing.T, d time.Duration) {
	t.Helper()
	old := Limit
	Limit = d
	t.Cleanup(func() { Limit = old })
}

// failed says how many failures the helper recorded.
func failed(r *recorder) int { return len(r.failures()) }

// TestTheWaitHelpers is the hang guard a test takes its order from: each helper fails the test at
// the limit, stops it there, and returns as soon as the state holds; and the clock scan that
// enforces the rule finds every clock call and skips the helpers.
func TestTheWaitHelpers(t *testing.T) {
	if !t.Run("Until fails at its limit and stops the test there, and returns once the state holds", func(t *testing.T) {
		shortLimit(t, 50*time.Millisecond)
		start := time.Now()
		returned := false
		r := run(t, func(tb testing.TB) {
			Until(tb, "a state that never comes", func() bool { return false })
			returned = true
		})
		if failed(r) != 1 {
			t.Fatalf("recorded %d fatals, want 1", failed(r))
		}
		if returned {
			t.Error("Until returned to its caller after running out; it must stop the test there")
		}
		if elapsed := time.Since(start); elapsed < Limit {
			t.Errorf("Until gave up after %v, before its limit of %v", elapsed, Limit)
		}

		looks := 0
		returned = false
		r = run(t, func(tb testing.TB) {
			Until(tb, "the third look", func() bool { looks++; return looks >= 3 })
			returned = true
		})
		if failed(r) != 0 || !returned || looks != 3 {
			t.Fatalf("returned %v after %d looks with fatals %v, want a return after 3 and none", returned, looks, r.failures())
		}
	}) {
		return
	}

	if !t.Run("Until lets other goroutines run on one processor", func(t *testing.T) {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
		var set atomic.Bool
		r := run(t, func(tb testing.TB) {
			go set.Store(true)
			Until(tb, "the other goroutine's flag", set.Load)
		})
		if f := r.failures(); len(f) != 0 {
			t.Fatalf("recorded fatals %v, want none", f)
		}
	}) {
		return
	}

	if !t.Run("Recv and Returns fail when nothing comes and give back what does", func(t *testing.T) {
		shortLimit(t, 50*time.Millisecond)
		if r := run(t, func(tb testing.TB) { Recv(tb, "a value nobody sends", make(chan int)) }); failed(r) != 1 {
			t.Fatalf("Recv recorded %d fatals, want 1", failed(r))
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if r := run(t, func(tb testing.TB) { Returns(tb, "work that never ends", func() { Never(ctx) }) }); failed(r) != 1 {
			t.Fatalf("Returns recorded %d fatals, want 1", failed(r))
		}

		ch := make(chan int, 1)
		ch <- 7
		var got int
		ran := false
		r := run(t, func(tb testing.TB) {
			got = Recv(tb, "the value", ch)
			Returns(tb, "quick work", func() { ran = true })
		})
		if failed(r) != 0 || got != 7 || !ran {
			t.Fatalf("got %d, ran %v with fatals %v, want 7, a run and none", got, ran, r.failures())
		}
	}) {
		return
	}

	if !t.Run("Timeout, Context and Deadline end after the limit, and Never ends with its context", func(t *testing.T) {
		shortLimit(t, 50*time.Millisecond)
		select {
		case <-Timeout():
		case <-time.After(time.Minute):
			t.Fatal("Timeout never fired")
		}
		ctx := Context(t)
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
			t.Fatal("the context never ended")
		}
		if d := Deadline(); time.Until(d) > Limit {
			t.Fatalf("the deadline is %v away, past the limit", time.Until(d))
		}

		held, cancel := context.WithCancel(context.Background())
		var cancelled atomic.Bool
		go func() {
			cancelled.Store(true)
			cancel()
		}()
		Never(held)
		if !cancelled.Load() {
			t.Fatal("Never returned before its context ended")
		}
	}) {
		return
	}

	if !t.Run("the limit is a minute unless the environment sets a valid one", func(t *testing.T) {
		env := func(v string) func(string) string {
			return func(k string) string {
				if k == "OUTWRIGHT_TEST_WAIT" {
					return v
				}
				return ""
			}
		}
		for v, want := range map[string]time.Duration{"5s": 5 * time.Second, "": time.Minute, "soon": time.Minute} {
			if got := limitFrom(env(v)); got != want {
				t.Errorf("OUTWRIGHT_TEST_WAIT=%q gives %v, want %v", v, got, want)
			}
		}
	}) {
		return
	}

	t.Run("the clock scan finds every kind of clock call and skips the helpers", func(t *testing.T) {
		got, err := ClockCalls("testdata", func(rel string) bool { return rel == "skipped_test.go" })
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"deadline_test.go:15: time.Now().Add",
			"deadline_test.go:16: time.Now().Add",
			"deadline_test.go:17: time.Now().Add",
			"deadline_test.go:18: time.Now().Sub",
			"deadline_test.go:19: Timeout",
			"deadline_test.go:20: IdleTimeout",
			"deadline_test.go:21: IdleTimeout",
			"deadline_test.go:22: time.Until",
			"fake_test.go:7: .DelayFetch",
			"fake_test.go:8: .ThrottleBatch",
			"fake_test.go:9: .Throttle",
			"fake_test.go:10: AcceptDelay",
			"fake_test.go:11: AcceptDelay",
			"named_test.go:11: probeWait",
			"named_test.go:12: retryDelay",
			"named_test.go:13: pollInterval",
			"named_test.go:14: settleWait",
			"named_test.go:15: idleTimeout",
			"named_test.go:16: timeout",
			"named_test.go:17: flushDelay",
			"named_test.go:34: FindWithin",
			"named_test.go:35: CodeLife",
			"named_test.go:35: Poll",
			"named_test.go:36: Handshake",
			"since_test.go:9: time.Since",
			"since_test.go:11: time.Since",
			"sleep_test.go:12: time.Sleep",
			"sleep_test.go:13: time.After",
			"sleep_test.go:14: time.NewTimer",
			"sleep_test.go:15: time.NewTicker",
			"sleep_test.go:16: time.Tick",
			"sleep_test.go:17: time.AfterFunc",
			"sleep_test.go:18: context.WithTimeout",
			"supporttest/support.go:8: time.Sleep",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("ClockCalls found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		all, err := ClockCalls("testdata", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range all {
			if strings.HasPrefix(g, "fakes/wait/") {
				t.Fatalf("ClockCalls reported the wait helpers: %s", g)
			}
		}
		if !slices.ContainsFunc(all, func(g string) bool { return strings.HasPrefix(g, "skipped_test.go:") }) {
			t.Fatalf("without a skip, ClockCalls left out skipped_test.go: %v", all)
		}
	})
}
