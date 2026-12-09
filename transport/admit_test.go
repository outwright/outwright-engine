// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// readUntil is a read (no job) that runs until release closes or its context ends.
func readUntil(release <-chan struct{}) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: "test.read", Title: "Read", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			select {
			case <-release:
				return commands.Result{}, nil
			case <-ctx.Done():
				return commands.Result{}, ctx.Err()
			}
		},
	}
}

// A read in flight counts as running: waited for, and cancelled, as a running job is.
func TestARunningReadIsWaitedForAndCancelled(t *testing.T) {
	s := newTestServer(t, readUntil(make(chan struct{})))
	c := dial(t, s)
	p := c.start(protocol.CommandRequest{Command: "test.read"})
	wait.Until(t, "the read in flight", func() bool { return s.inFlight() == 1 })
	ended, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	if err := s.WaitRunning(ended); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with a read in flight: %v", err)
	}
	s.CancelRunning()
	if end := p.end(); end.Type != protocol.TypeError {
		t.Fatalf("the read after a cancel: %+v", end)
	}
	if err := s.WaitRunning(wait.Context(t)); err != nil {
		t.Fatalf("after the read ended: %v", err)
	}
}

// A daemon told to stop when done stops after a read in flight too.
func TestWhenDoneWaitsForARead(t *testing.T) {
	release := make(chan struct{})
	cfg := testConfig(t, readUntil(release))
	s, done := serving(t, cfg)
	waitForSocket(t, cfg.Home)
	c := dialSocket(t, cfg.Home)
	p := c.start(protocol.CommandRequest{Command: "test.read"})
	wait.Until(t, "the read in flight", func() bool { return s.inFlight() == 1 })
	if end := stop(c, map[string]string{"when_done": "true"}); end.Type != protocol.TypeResult {
		t.Fatalf("stop: %+v", end)
	}
	// The stop was handled within its prompt, which has ended.
	if s.stopped() {
		t.Fatal("stopped with a read in flight")
	}
	close(release)
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("the read: %+v", end)
	}
	stops(t, done)
}
