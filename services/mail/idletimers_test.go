// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// idleTimers stand in for the IMAP IDLE's timers (Config.idleTimer): none runs until the test
// fires it, so an IDLE runs its time when the test says, never because a clock ran out.
type idleTimers struct {
	mu    sync.Mutex
	armed []*idleTimer
}

type idleTimer struct {
	d time.Duration
	f func()
	// taken: next has handed it to the test (under idleTimers.mu).
	taken bool

	mu            sync.Mutex
	stopped, done bool
}

func (h *idleTimers) afterFunc(d time.Duration, f func()) func() bool {
	tm := &idleTimer{d: d, f: f}
	h.mu.Lock()
	h.armed = append(h.armed, tm)
	h.mu.Unlock()
	return tm.stop
}

func (tm *idleTimer) stop() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	live := !tm.stopped && !tm.done
	tm.stopped = true
	return live
}

func (tm *idleTimer) isStopped() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.stopped
}

// fire does the timer's work now, as its time running out would, unless it was stopped.
func (tm *idleTimer) fire() {
	tm.mu.Lock()
	live := !tm.stopped && !tm.done
	tm.done = true
	tm.mu.Unlock()
	if live {
		tm.f()
	}
}

// next waits for the next timer of d, in the order they started, that is not stopped.
func (h *idleTimers) next(t *testing.T, d time.Duration) *idleTimer {
	t.Helper()
	var found *idleTimer
	wait.Until(t, fmt.Sprintf("an IDLE timer of %v to start", d), func() bool {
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
