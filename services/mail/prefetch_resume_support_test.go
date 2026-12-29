// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// handTimers are timers the test runs out by hand: each started one's wait and what it does.
type handTimers struct {
	mu      sync.Mutex
	started []handTimer
}

type handTimer struct {
	wait    time.Duration
	does    func()
	stopped *atomic.Bool
}

func (h *handTimers) start(d time.Duration, f func()) (stop func() bool) {
	stopped := &atomic.Bool{}
	h.mu.Lock()
	h.started = append(h.started, handTimer{wait: d, does: f, stopped: stopped})
	h.mu.Unlock()
	return func() bool { return !stopped.Swap(true) }
}

// next is the first timer started and not yet run out, once one is.
func (h *handTimers) next(t *testing.T) handTimer {
	t.Helper()
	var got handTimer
	wait.Until(t, "a timer to start", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for i, timer := range h.started {
			if !timer.stopped.Load() {
				got = timer
				h.started = append(h.started[:i:i], h.started[i+1:]...)
				return true
			}
		}
		return false
	})
	return got
}

// jitterTop is the jitter at its top, which leaves a paused server's wait whole.
func jitterTop(n int64) int64 { return n - 1 }
