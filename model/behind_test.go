// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// Work run behind an answer is ended by Halt, which waits for it; while halted nothing new starts,
// and after Open it does again.
func TestBehindHaltsAndWaits(t *testing.T) {
	var b Behind
	started, stopping, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var ended atomic.Bool
	if !b.Go(context.Background(), func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopping)
		<-finish
		ended.Store(true)
	}) {
		t.Fatal("refused while open")
	}
	wait.Recv(t, "the work to start", started)
	// Halt ends the work and waits for it: with the work held past its end, Halt is still waiting
	// when its own context ends.
	halting, stopHalt := context.WithCancel(context.Background())
	halted := make(chan error, 1)
	go func() { halted <- b.Halt(halting) }()
	wait.Recv(t, "the work to be ended", stopping)
	stopHalt()
	if err := wait.Recv(t, "Halt to give up", halted); err == nil {
		t.Fatal("Halt returned before the work ended")
	}
	close(finish)
	if err := b.Halt(wait.Context(t)); err != nil {
		t.Fatal(err)
	}
	if !ended.Load() {
		t.Fatal("Halt returned before the work ended")
	}
	if b.Go(context.Background(), func(context.Context) { t.Error("ran while halted") }) {
		t.Error("taken while halted")
	}
	b.Open()
	done := make(chan struct{})
	if !b.Go(context.Background(), func(context.Context) { close(done) }) {
		t.Fatal("refused after Open")
	}
	<-done
	b.Wait()
}

// A caller's context ending does not end the work (it runs past the answer); Halt's does bound the
// wait for work that ignores its end.
func TestBehindOutlivesItsCaller(t *testing.T) {
	var b Behind
	caller, cancel := context.WithCancel(context.Background())
	release, checked := make(chan struct{}), make(chan struct{})
	b.Go(caller, func(ctx context.Context) {
		// A cancel reaches the contexts made from the one cancelled before it returns.
		cancel()
		if ctx.Err() != nil {
			t.Error("ended with its caller")
		}
		close(checked)
		<-release
	})
	wait.Recv(t, "the work to check its context", checked)
	past, stop := context.WithDeadline(context.Background(), time.Now())
	defer stop()
	var err error
	wait.Returns(t, "Halt with its ctx over", func() { err = b.Halt(past) })
	if err == nil {
		t.Error("Halt waited past its ctx")
	}
	close(release)
	b.Wait()
}
