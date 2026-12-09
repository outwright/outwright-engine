// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// backoffWait is one wait keepUpkeep started: how long, and the channel that ends it.
type backoffWait struct {
	d   time.Duration
	end chan time.Time
}

// An upkeep that fails is tried again after a while, never left until the engine restarts: the
// waits grow, and one that then succeeds waits for the store to want it again.
func TestAFailedUpkeepIsTriedAgain(t *testing.T) {
	var runs atomic.Int32
	waits := make(chan backoffWait, 8)
	after := func(d time.Duration) <-chan time.Time {
		w := backoffWait{d: d, end: make(chan time.Time, 1)}
		waits <- w
		return w.end
	}
	wanted := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		keepUpkeep(ctx, slog.New(slog.DiscardHandler), wanted, upkeepBackoff{first: 10 * time.Millisecond, most: 40 * time.Millisecond, after: after},
			func(context.Context) error {
				if runs.Add(1) < 4 {
					return errors.New("disk full")
				}
				return nil
			})
	}()
	t.Cleanup(func() {
		cancel()
		wait.Recv(t, "the upkeep to end", done)
	})
	for i, want := range []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond} {
		w := wait.Recv(t, "a wait after a failure: a failure stopped the upkeep", waits)
		if w.d != want || runs.Load() != int32(i+1) {
			t.Fatalf("after %d runs, waited %v, want %v", runs.Load(), w.d, want)
		}
		w.end <- time.Now()
	}
	// Done, it waits for the store to want it: taking this want proves it is waiting, and it has run
	// no more meanwhile.
	select {
	case wanted <- struct{}{}:
	case w := <-waits:
		t.Fatalf("done, it waits %v to run again unwanted", w.d)
	case <-wait.Timeout():
		t.Fatal("done, the upkeep never waited for the store to want it")
	}
	if n := runs.Load(); n != 4 && n != 5 {
		t.Errorf("ran %d times: done, it ran again unwanted", n)
	}
	wait.Until(t, "the run the store wanted", func() bool { return runs.Load() == 5 })
}
