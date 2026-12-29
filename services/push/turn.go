// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"slices"
	"sync"
)

// turn is the one operation's turn: the store's push device and registrations, and the relay's
// view of them, change in one operation at a time. Those waiting get it first come, first served.
// Only background work waits for it: the owner's calls hand their work behind the answer. Its
// zero value is free.
type turn struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
}

// take waits for the turn; false when ctx ended first (a ctx already ended never takes it).
func (t *turn) take(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	t.mu.Lock()
	if !t.busy {
		t.busy = true
		t.mu.Unlock()
		return true
	}
	ch := make(chan struct{})
	t.waiters = append(t.waiters, ch)
	t.mu.Unlock()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.waiters, ch); i >= 0 {
		t.waiters = slices.Delete(t.waiters, i, i+1)
		return false
	}
	// The turn came as the wait ended: it goes on to the next in line.
	t.handOn()
	return false
}

// give hands the turn to the next in line, or frees it. Only the holder gives it.
func (t *turn) give() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.handOn()
}

func (t *turn) handOn() {
	if len(t.waiters) == 0 {
		t.busy = false
		return
	}
	next := t.waiters[0]
	t.waiters = t.waiters[1:]
	close(next)
}
