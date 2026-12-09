// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// deadlineContext is a context whose deadline the test runs out by hand (end).
type deadlineContext struct {
	context.Context
	done  chan struct{}
	once  sync.Once
	ended atomic.Bool
}

func newDeadlineContext() *deadlineContext {
	return &deadlineContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *deadlineContext) end() {
	c.once.Do(func() {
		c.ended.Store(true)
		close(c.done)
	})
}

func (c *deadlineContext) Done() <-chan struct{} { return c.done }

func (c *deadlineContext) Err() error {
	if c.ended.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

// TestACommandStopsWhenItsContextEnds: a command waiting on a server that answers slowly returns
// once its context ends, not when the server answers (a background refresh on iOS has a budget),
// says it was cut short, and the connection is closed, its state past knowing.
func TestACommandStopsWhenItsContextEnds(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver(message("slow"), "INBOX")
	c := inbox(t, s)
	s.HoldFetches()
	ctx := newDeadlineContext()
	ended := make(chan error, 1)
	go func() {
		_, err := c.Summaries(ctx, []uint32{uid})
		ended <- err
	}()
	wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
	ctx.end()
	// Returned while the server still holds the answer.
	err := wait.Recv(t, "the command to end with its context", ended)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want the context's", err)
	}
	if _, err := c.Select(bg, "INBOX"); err == nil {
		t.Fatal("the connection cut short is still used")
	}
}

// A command whose context has already ended sends nothing and leaves the connection as it was.
func TestACommandAlreadyCancelledLeavesTheConnection(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(message("kept"), "INBOX")
	c := inbox(t, s)
	gone, cancel := context.WithCancel(bg)
	cancel()
	if _, err := c.Select(gone, "INBOX"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the context's", err)
	}
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatalf("the next command: %v", err)
	}
}
