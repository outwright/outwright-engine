// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"slices"
	"sync"
)

// turn is the one operation's turn: the store's push device and registrations, and the relay's
// view of them, change in one operation at a time. Those waiting get it first come, first served,
// but the owner's own operations (takeFirst) go before the background's, and a long background
// operation (RenewAll) hands it over at its next pause while the owner waits. Its zero value is
// free.
type turn struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
	// firsts is how many of waiters, at their front, came by takeFirst.
	firsts int
}

// take waits for the turn; false when ctx ended first (a ctx already ended never takes it).
func (t *turn) take(ctx context.Context) bool { return t.wait(ctx, false) }

// takeFirst is take for the owner's own operation: it waits behind the holder and the owner's
// other operations waiting, but before the background's.
func (t *turn) takeFirst(ctx context.Context) bool { return t.wait(ctx, true) }

func (t *turn) wait(ctx context.Context, first bool) bool {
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
	if first {
		t.waiters = slices.Insert(t.waiters, t.firsts, ch)
		t.firsts++
	} else {
		t.waiters = append(t.waiters, ch)
	}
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
		if i < t.firsts {
			t.firsts--
		}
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
	if t.firsts > 0 {
		t.firsts--
	}
	close(next)
}

// ownerWaiting is whether an owner's operation (takeFirst) waits for the turn.
func (t *turn) ownerWaiting() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.firsts > 0
}

// waiting is how many wait for the turn: a test's sign that an operation stands in line.
func (t *turn) waiting() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiters)
}
