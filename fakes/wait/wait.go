// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package wait holds the only clock a test may touch: a hang guard that fails the test when it
// runs out. A test's order comes from gates (held channels, the fakes' holds) or from waiting on
// the state itself through these helpers; the limit only catches a hang, and running out fails
// the test there and then.
package wait

import (
	"context"
	"os"
	"testing"
	"time"
)

// Limit is how long a helper waits before it fails the test: one minute, or OUTWRIGHT_TEST_WAIT
// (a duration such as 5s) when set, for the break checks that prove a test still fails.
var Limit = limitFrom(os.Getenv)

// poll is the pause between two looks at a state; the poller sleeps so that, on a starved
// machine, the goroutine it waits for gets to run.
const poll = 5 * time.Millisecond

func limitFrom(getenv func(string) string) time.Duration {
	if v := getenv("OUTWRIGHT_TEST_WAIT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return time.Minute
}

// Until polls cond until it holds, and fails the test when Limit passes first.
func Until(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(Limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("the wait ran out after %v: %s", Limit, what)
			return
		}
		time.Sleep(poll)
	}
}

// Recv returns the next value from ch, and fails the test when Limit passes first.
func Recv[T any](t testing.TB, what string, ch <-chan T) T {
	t.Helper()
	timer := time.NewTimer(Limit)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("the wait ran out after %v: %s", Limit, what)
	}
	var zero T
	return zero
}

// Returns runs f in a goroutine and waits for it to return, failing the test when Limit passes
// first.
func Returns(t testing.TB, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	Recv(t, what, done)
}

// Timeout fires after Limit, for a select with several cases; its case fails the test.
func Timeout() <-chan time.Time { return time.After(Limit) }

// Deadline is a deadline Limit from now, for a product call that takes one: a hang guard, never
// what decides the outcome.
func Deadline() time.Time { return time.Now().Add(Limit) }

// Context is a context that ends after Limit, cancelled when the test ends.
func Context(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), Limit)
	t.Cleanup(cancel)
	return ctx
}

// Never blocks until ctx ends: a fake that never answers.
func Never(ctx context.Context) { <-ctx.Done() }
