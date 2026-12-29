// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// step is one named check of a scenario; scenario runs them in order and stops at the first that fails.
type step struct {
	name string
	run  func(t *testing.T)
}

func scenario(t *testing.T, steps ...step) {
	t.Helper()
	for _, s := range steps {
		if !t.Run(s.name, s.run) {
			return
		}
	}
}

func TestBehindHaltsAndWaits(t *testing.T) {
	var b Behind
	var once sync.Once
	finish := make(chan struct{})
	release := func() { once.Do(func() { close(finish) }) }
	t.Cleanup(release)
	started, stopping := make(chan struct{}), make(chan struct{})
	var ended atomic.Bool
	scenario(t,
		step{"Halt ends the work and waits for it, and gives up when its own context ends first", func(t *testing.T) {
			if !b.Go(context.Background(), func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				close(stopping)
				<-finish // held past its end until the test lets it go
				ended.Store(true)
			}) {
				t.Fatal("refused while open")
			}
			wait.Recv(t, "the work to start", started)
			halting, giveUp := context.WithCancel(context.Background())
			halted := make(chan error, 1)
			go func() { halted <- b.Halt(halting) }()
			wait.Recv(t, "the work to be ended", stopping)
			giveUp()
			if err := wait.Recv(t, "Halt to give up", halted); err == nil {
				t.Fatal("Halt returned before the work ended")
			}
			release()
			if err := b.Halt(wait.Context(t)); err != nil || !ended.Load() {
				t.Fatalf("Halt: %v, work ended %v", err, ended.Load())
			}
		}},
		step{"nothing new starts while halted, and work does again after Open", func(t *testing.T) {
			if b.Go(context.Background(), func(context.Context) { t.Error("ran while halted") }) {
				t.Error("taken while halted")
			}
			b.Open()
			done := make(chan struct{})
			if !b.Go(context.Background(), func(context.Context) { close(done) }) {
				t.Fatal("refused after Open")
			}
			wait.Recv(t, "the work to run after Open", done)
			b.Wait()
		}},
		step{"the work outlives its caller, and Halt bounds the wait for work that ignores its end", func(t *testing.T) {
			caller, cancel := context.WithCancel(context.Background())
			hold, checked := make(chan struct{}), make(chan struct{})
			let := closeOnce(hold)
			t.Cleanup(let)
			b.Go(caller, func(ctx context.Context) {
				cancel() // a cancel reaches the contexts made from the one cancelled before it returns
				if ctx.Err() != nil {
					t.Error("ended with its caller")
				}
				close(checked)
				<-hold
			})
			wait.Recv(t, "the work to check its context", checked)
			past, stop := context.WithDeadline(context.Background(), time.Now())
			defer stop()
			var err error
			wait.Returns(t, "Halt with its ctx over", func() { err = b.Halt(past) })
			if err == nil {
				t.Error("Halt waited past its ctx")
			}
			let()
			b.Wait()
		}},
	)
}

// closeOnce is a func that closes ch once, however often it is called.
func closeOnce(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}
