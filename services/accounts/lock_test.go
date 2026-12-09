// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/services/accounts"
)

// Swift's aCancelledWaitForTheAccountEndsAtOnce, at the lock: a wait whose ctx ends gives up
// at once, without the turn.
func TestAWaitWhoseContextEndsGivesUpAtOnce(t *testing.T) {
	var l accounts.Lock
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Acquire(ctx) }()
	wait.Until(t, "the second wait queued", func() bool { return l.Waiting() == 1 })
	cancel()
	// The turn is still held here: the wait ends on its ctx alone.
	if err := wait.Recv(t, "the cancelled wait ended while the turn is held", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	l.Release()
}

// Swift's aCancelledCalendarWaitLeavesTheTurnWithItsHolder, at the lock: a wait given up leaves
// the turn with its holder, and the next in line gets it only when the holder lets go.
func TestAWaitGivenUpLeavesTheTurnWithItsHolder(t *testing.T) {
	var l accounts.Lock
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Acquire(ctx); err == nil {
		t.Fatal("an ended wait got the turn")
	}
	got := make(chan error, 1)
	go func() { got <- l.Acquire(context.Background()) }()
	wait.Until(t, "the next in line queued", func() bool { return l.Waiting() == 1 })
	select {
	case <-got:
		t.Fatal("the next in line got the turn while it was held")
	default:
	}
	l.Release()
	if err := wait.Recv(t, "the turn handed on", got); err != nil {
		t.Fatal(err)
	}
	l.Release()
}

func TestATimedOutWaitIsItsDeadline(t *testing.T) {
	var l accounts.Lock
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	if err := l.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestEveryOneOfAnAccountSharesItsLock(t *testing.T) {
	var locks accounts.Locks
	if locks.For("a") != locks.For("a") {
		t.Error("two locks for one account")
	}
	if locks.For("a") == locks.For("b") {
		t.Error("one lock for two accounts")
	}
	if err := locks.For("a").Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := locks.For("b").Acquire(wait.Context(t)); err != nil {
		t.Fatalf("another account waited: %v", err)
	}
}

// Swift's AccountLock is first come, first served: an unordered hand-off lets a busy IDLE loop,
// asking again at once, starve the queue.
func TestWaitersGetTheTurnInTheOrderTheyAsked(t *testing.T) {
	var l accounts.Lock
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	order := make(chan int, 3)
	for i := range 3 {
		go func() {
			if err := l.Acquire(context.Background()); err != nil {
				t.Error(err)
				return
			}
			order <- i
			l.Release()
		}()
		wait.Until(t, fmt.Sprintf("waiter %d queued", i), func() bool { return l.Waiting() == i+1 })
	}
	l.Release()
	for want := range 3 {
		if got := wait.Recv(t, "the turn handed on", order); got != want {
			t.Fatalf("turn %d went to waiter %d", want, got)
		}
	}
}

// The holder can tell the owner's work waits for the turn (to hand it over early), and the
// background's waiting does not count; a given-up wait of the owner's stops counting.
func TestTheHolderSeesTheOwnerWaiting(t *testing.T) {
	var l accounts.Lock
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l.OwnerWaiting() {
		t.Fatal("no one waits")
	}
	go func() { _ = l.Acquire(context.Background()) }()
	wait.Until(t, "the background's wait queued", func() bool { return l.Waiting() == 1 })
	if l.OwnerWaiting() {
		t.Fatal("the background's wait counted as the owner's")
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() { got <- l.AcquireFirst(ctx) }()
	wait.Until(t, "the owner's wait seen", l.OwnerWaiting)
	cancel()
	wait.Recv(t, "the owner's given-up wait ended", got)
	if l.OwnerWaiting() {
		t.Error("a given-up wait still counts")
	}
}
