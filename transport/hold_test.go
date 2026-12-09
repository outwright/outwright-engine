// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// TestHeldCommandsWaitAndBroadcastsFlow: while the server is held, a command waits for Release,
// and a broadcast still reaches its listeners.
func TestHeldCommandsWaitAndBroadcastsFlow(t *testing.T) {
	s := newTestServer(t)
	listener := dial(t, s, withBroadcasts())
	c := dial(t, s)
	s.Hold()
	p := c.start(protocol.CommandRequest{Command: protocol.CommandCatalog})
	wait.Until(t, "the command to wait for the release", func() bool { return s.WaitingRelease() == 1 })
	if len(c.sessionEvents(p.session)) > 0 {
		t.Fatal("a command ran while held")
	}
	s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: []byte(`{}`)})
	wait.Until(t, "the broadcast while held", func() bool { return len(listener.gotBroadcasts()) > 0 })
	s.Release()
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("after release: %+v", end)
	}
}

// TestWaitRunningIgnoresWaitingJobs: a job waiting on the owner isn't running; one that runs is
// waited for until the context ends.
func TestWaitRunningIgnoresWaitingJobs(t *testing.T) {
	s := newTestServer(t, blocking, asking)
	c := dial(t, s)
	parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, parked) == StateWaiting })
	if err := s.WaitRunning(wait.Context(t)); err != nil {
		t.Fatalf("with only a waiting job: %v", err)
	}
	c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	ended, stop := context.WithDeadline(context.Background(), time.Now())
	defer stop()
	if err := s.WaitRunning(ended); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with a running job: %v", err)
	}
}

// TestCancelRunningLeavesWaitingJobs: CancelRunning ends what runs and leaves what waits on the
// owner.
func TestCancelRunningLeavesWaitingJobs(t *testing.T) {
	s := newTestServer(t, blocking, asking)
	c := dial(t, s)
	running := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, parked) == StateWaiting })
	s.CancelRunning()
	wait.Until(t, "the running job to end", func() bool { return stateOf(t, c, running) == StateCancelled })
	if got := stateOf(t, c, parked); got != StateWaiting {
		t.Fatalf("the waiting job is %q", got)
	}
}

// TestAReleasedLockCanBeRetaken: a home lock let go for a suspension is taken again on resume, and
// a lock another daemon took meanwhile is ErrRunning.
func TestAReleasedLockCanBeRetaken(t *testing.T) {
	home := shortHome(t)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := LockHome(home)
	if err != nil {
		t.Fatal(err)
	}
	lock.Release()
	other, err := LockHome(home)
	if err != nil {
		t.Fatalf("released, the lock is still held: %v", err)
	}
	if err := lock.Retake(); !errors.Is(err, ErrRunning) {
		t.Fatalf("retaken while another holds it: %v", err)
	}
	other.Release()
	if err := lock.Retake(); err != nil {
		t.Fatalf("retake: %v", err)
	}
	if _, err := LockHome(home); !errors.Is(err, ErrRunning) {
		t.Fatalf("retaken, the lock keeps no one out: %v", err)
	}
	lock.Release()
}

// A job waiting on an answer that comes while the server is held goes on only once it is released:
// the store it would write to is closed until then.
func TestAnAnswerWhileHeldWaitsForRelease(t *testing.T) {
	s := newTestServer(t, asking)
	reply := make(chan struct{})
	c := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) {
		<-reply
		return protocol.Answer{Text: "Inbox"}, true
	}))
	p := c.start(protocol.CommandRequest{Command: "test.ask", ExpectOwner: true})
	id := p.jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, id) == StateWaiting })
	s.Hold()
	close(reply)
	wait.Until(t, "the answered job to wait for the release", func() bool { return s.WaitingRelease() == 1 })
	if got := stateOf(t, c, id); got != StateWaiting {
		t.Fatalf("answered while held, the job is %q", got)
	}
	s.Release()
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("after release: %+v", end)
	}
}
