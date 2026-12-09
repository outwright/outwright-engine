// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"slices"
	"sync"

	"github.com/outwright/outwright-engine/model"
)

// Lock is one account's turn to talk to its servers, shared by everything that talks to them for
// the account. The turn goes to those waiting first come, first served (as Swift's AccountLock),
// so a loop that asks again at once (IDLE) cannot starve the others. Its zero value is free.
type Lock struct {
	mu      sync.Mutex
	busy    bool
	waiters []chan struct{}
	// firsts is how many of waiters, at their front, came by AcquireFirst.
	firsts int
	// claims are pieces of work taken out of the turn (a send under way, Claim): whoever holds the
	// turn meanwhile leaves them alone.
	claims map[int64]bool
}

// Claim marks key (a queued change's id) as being done outside the turn by its caller; false when
// another has it already. Claimed in the turn and released by Unclaim, a change is done by one at
// a time across everything that shares the account's turn.
func (l *Lock) Claim(key int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.claims[key] {
		return false
	}
	if l.claims == nil {
		l.claims = map[int64]bool{}
	}
	l.claims[key] = true
	return true
}

// Claimed is whether key is being done outside the turn.
func (l *Lock) Claimed(key int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.claims[key]
}

// Unclaim releases what Claim took.
func (l *Lock) Unclaim(key int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.claims, key)
}

// Acquire waits for the turn. When ctx ends first it gives up the wait at once, without the turn,
// and is ctx's error; a ctx already ended never takes the turn.
func (l *Lock) Acquire(ctx context.Context) error { return l.acquire(ctx, false) }

// AcquireFirst is Acquire for the owner's own work: it waits behind the holder and the owner's
// other work waiting, but before everything else waiting.
func (l *Lock) AcquireFirst(ctx context.Context) error { return l.acquire(ctx, true) }

func (l *Lock) acquire(ctx context.Context, first bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.busy {
		l.busy = true
		l.mu.Unlock()
		return nil
	}
	turn := make(chan struct{})
	if first {
		l.waiters = slices.Insert(l.waiters, l.firsts, turn)
		l.firsts++
	} else {
		l.waiters = append(l.waiters, turn)
	}
	l.mu.Unlock()
	select {
	case <-turn:
		return nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(l.waiters, turn); i >= 0 {
		l.waiters = slices.Delete(l.waiters, i, i+1)
		if i < l.firsts {
			l.firsts--
		}
		return ctx.Err()
	}
	// The turn came as the wait ended: it goes on to the next in line.
	l.handOn()
	return ctx.Err()
}

// OwnerWaiting is whether the owner's work (AcquireFirst) waits for the turn: its holder, a long
// piece of background work, hands the turn over at its next pause instead of finishing first.
func (l *Lock) OwnerWaiting() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.firsts > 0
}

// Waiting is how many wait for the turn now: a test's sign that work has reached the turn and
// stands in line for it.
func (l *Lock) Waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.waiters)
}

// Release hands the turn to the next in line, or frees it. Only the holder releases.
func (l *Lock) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.handOn()
}

func (l *Lock) handOn() {
	if len(l.waiters) == 0 {
		l.busy = false
		return
	}
	next := l.waiters[0]
	l.waiters = l.waiters[1:]
	if l.firsts > 0 {
		l.firsts--
	}
	close(next)
}

// Locks is every account's Lock, one per account however many ask for it.
type Locks struct {
	mu    sync.Mutex
	locks map[model.AccountID]*Lock
}

// For is the account's lock.
func (l *Locks) For(id model.AccountID) *Lock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = map[model.AccountID]*Lock{}
	}
	lock, ok := l.locks[id]
	if !ok {
		lock = &Lock{}
		l.locks[id] = lock
	}
	return lock
}
