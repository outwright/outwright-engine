// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package wait

import (
	"context"
	"fmt"
	"runtime"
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

func TestUntilFailsWhenItRunsOut(t *testing.T) {
	shortLimit(t, 50*time.Millisecond)
	start := time.Now()
	returned := false
	r := run(t, func(tb testing.TB) {
		Until(tb, "a state that never comes", func() bool { return false })
		returned = true
	})
	if got := len(r.failures()); got != 1 {
		t.Fatalf("recorded %d fatals, want 1", got)
	}
	if returned {
		t.Error("Until returned to its caller after running out; it must stop the test there")
	}
	if elapsed := time.Since(start); elapsed < Limit {
		t.Errorf("Until gave up after %v, before its limit of %v", elapsed, Limit)
	}
}

func TestUntilReturnsOnceTheStateHolds(t *testing.T) {
	looks := 0
	returned := false
	r := run(t, func(tb testing.TB) {
		Until(tb, "the third look", func() bool { looks++; return looks >= 3 })
		returned = true
	})
	if f := r.failures(); len(f) != 0 {
		t.Fatalf("recorded fatals %v, want none", f)
	}
	if !returned || looks != 3 {
		t.Errorf("returned %v after %d looks, want a return after 3", returned, looks)
	}
}

func TestUntilLetsOtherGoroutinesRun(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	var set atomic.Bool
	r := run(t, func(tb testing.TB) {
		go set.Store(true)
		Until(tb, "the other goroutine's flag", set.Load)
	})
	if f := r.failures(); len(f) != 0 {
		t.Fatalf("recorded fatals %v, want none", f)
	}
}

func TestRecvFailsWhenNothingArrives(t *testing.T) {
	shortLimit(t, 50*time.Millisecond)
	r := run(t, func(tb testing.TB) {
		Recv(tb, "a value nobody sends", make(chan int))
	})
	if got := len(r.failures()); got != 1 {
		t.Fatalf("recorded %d fatals, want 1", got)
	}
}

func TestRecvReturnsTheValue(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 7
	var got int
	r := run(t, func(tb testing.TB) { got = Recv(tb, "the value", ch) })
	if f := r.failures(); len(f) != 0 || got != 7 {
		t.Fatalf("got %d with fatals %v, want 7 and none", got, f)
	}
}

func TestReturnsFailsWhenTheWorkHangs(t *testing.T) {
	shortLimit(t, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := run(t, func(tb testing.TB) {
		Returns(tb, "work that never ends", func() { Never(ctx) })
	})
	if got := len(r.failures()); got != 1 {
		t.Fatalf("recorded %d fatals, want 1", got)
	}
}

func TestReturnsWaitsForTheWork(t *testing.T) {
	ran := false
	r := run(t, func(tb testing.TB) { Returns(tb, "quick work", func() { ran = true }) })
	if f := r.failures(); len(f) != 0 || !ran {
		t.Fatalf("ran %v with fatals %v, want a run and none", ran, f)
	}
}

func TestTimeoutFiresAfterTheLimit(t *testing.T) {
	shortLimit(t, 50*time.Millisecond)
	select {
	case <-Timeout():
	case <-time.After(time.Minute):
		t.Fatal("Timeout never fired")
	}
}

func TestContextEndsAfterTheLimit(t *testing.T) {
	shortLimit(t, 50*time.Millisecond)
	ctx := Context(t)
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
		t.Fatal("the context never ended")
	}
}

func TestNeverReturnsWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var cancelled atomic.Bool
	go func() {
		cancelled.Store(true)
		cancel()
	}()
	Never(ctx)
	if !cancelled.Load() {
		t.Fatal("Never returned before its context ended")
	}
}

func TestLimitHonoursTheEnvironment(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "OUTWRIGHT_TEST_WAIT" {
				return v
			}
			return ""
		}
	}
	if got := limitFrom(env("5s")); got != 5*time.Second {
		t.Errorf("OUTWRIGHT_TEST_WAIT=5s gives %v, want 5s", got)
	}
	if got := limitFrom(env("")); got != time.Minute {
		t.Errorf("no OUTWRIGHT_TEST_WAIT gives %v, want 1m", got)
	}
	if got := limitFrom(env("soon")); got != time.Minute {
		t.Errorf("an unparsable OUTWRIGHT_TEST_WAIT gives %v, want 1m", got)
	}
}
