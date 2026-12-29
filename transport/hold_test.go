// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// stops waits for the daemon to stop, which it must do cleanly (Listen answering nil, so the
// process exits 0 and launchd leaves it stopped).
func stops(t *testing.T, s *Server, done <-chan error) {
	t.Helper()
	// The answers are in: the time the daemon gives its clients to go is over.
	close(s.graceOver)
	if err := wait.Recv(t, "the daemon to stop", done); err != nil {
		t.Errorf("the daemon stopped with %v", err)
	}
}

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

func stop(c *testClient, params map[string]string) protocol.Event {
	return c.control(protocol.ControlStop, params)
}

func TestHoldingAndStopping(t *testing.T) {
	read := readUntil(make(chan struct{})) // runs until the daemon cancels it
	ended := make(chan string, 64)
	cfg := testConfig(t, blocking, asking, read)
	cfg.Registry.OnConnEnded(func(conn string) { ended <- conn })
	s, done := serving(t, cfg)
	waitForSocket(t, cfg.Home)
	listener := dial(t, s, withBroadcasts())
	c := dialSocket(t, cfg.Home)

	scenario(t,
		step{"while held a command waits for the release and broadcasts still flow; an answer that comes while held waits too", func(t *testing.T) {
			s.Hold()
			p := c.start(protocol.CommandRequest{Command: protocol.CommandCatalog})
			wait.Until(t, "the command to wait for the release", func() bool { return s.WaitingRelease() == 1 })
			if len(c.sessionEvents(p.session)) > 0 {
				t.Fatal("a command ran while held")
			}
			s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: []byte(`{}`)})
			wait.Until(t, "the broadcast while held", func() bool { return listener.gotBroadcast(protocol.TypeMail) })
			s.Release()
			if end := p.end(); end.Type != protocol.TypeResult {
				t.Fatalf("after release: %+v", end)
			}

			reply := make(chan struct{})
			answerNow := closing(reply)
			t.Cleanup(answerNow)
			answerer := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) {
				<-reply
				return protocol.Answer{Text: "Inbox"}, true
			}))
			ap := answerer.start(protocol.CommandRequest{Command: "test.ask", ExpectOwner: true})
			id := ap.jobID()
			jobWhere(t, answerer, id, StateWaiting)
			s.Hold()
			answerNow()
			wait.Until(t, "the answered job to wait for the release", func() bool { return s.WaitingRelease() == 1 })
			if got := stateOf(t, answerer, id); got != StateWaiting {
				t.Fatalf("answered while held, the job is %q", got)
			}
			s.Release()
			if end := ap.end(); end.Type != protocol.TypeResult {
				t.Fatalf("after release: %+v", end)
			}
		}},
		step{"a job waiting on the owner is not running; running jobs are waited for and cancelled, and a read in flight counts as one", func(t *testing.T) {
			parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
			jobWhere(t, c, parked, StateWaiting)
			if err := s.WaitRunning(wait.Context(t)); err != nil {
				t.Fatalf("with only a waiting job: %v", err)
			}
			running := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			read := c.start(protocol.CommandRequest{Command: "test.read"})
			wait.Until(t, "the read in flight", func() bool { return s.inFlight() == 1 })
			expired, cancel := context.WithDeadline(context.Background(), time.Now())
			defer cancel()
			if err := s.WaitRunning(expired); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("with running work: %v", err)
			}
			s.CancelRunning()
			jobWhere(t, c, running, StateCancelled)
			if got := stateOf(t, c, parked); got != StateWaiting {
				t.Fatalf("the waiting job is %q", got)
			}
			if end := read.end(); end.Type != protocol.TypeError {
				t.Fatalf("the read after a cancel: %+v", end)
			}
			if err := s.WaitRunning(wait.Context(t)); err != nil {
				t.Fatalf("after the work ended: %v", err)
			}
			c.control(protocol.ControlCancel, map[string]string{"id": parked})
		}},
		step{"the home lock let go for a suspension is taken again on resume, and a lock another daemon took meanwhile is ErrRunning", func(t *testing.T) {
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
		}},
		step{"the commands hear of a connection that went, by the id their requests carried", func(t *testing.T) {
			gone := dialSocket(t, cfg.Home)
			_ = gone.nc.Close()
			if id := wait.Recv(t, "word that the connection went", ended); id == "" {
				t.Error("told of a connection with no id")
			}
		}},
		step{"stop refuses while a job runs or waits, takes one of force and when-done, and when-done stops after the last job", func(t *testing.T) {
			running := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
			end := stop(c, nil)
			var p struct {
				Jobs []Snapshot `json:"jobs"`
			}
			if end.Code != protocol.CodeJobsRunning || json.Unmarshal(end.Payload, &p) != nil || len(p.Jobs) == 0 {
				t.Fatalf("stop with a job running: %+v", end)
			}
			if s.stopped() {
				t.Fatal("the daemon stopped")
			}
			if end := stop(c, map[string]string{"force": "true", "when_done": "true"}); end.Code != protocol.CodeInvalidInput {
				t.Fatalf("both: %+v", end)
			}
			c.control(protocol.ControlCancel, map[string]string{"id": running})
			parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
			jobWhere(t, c, parked, StateWaiting)
			if end := stop(c, nil); end.Code != protocol.CodeJobsRunning {
				t.Fatalf("stop with a job waiting on the owner: %+v", end)
			}
			// The stop answers while the job still waits, and the daemon refuses what comes after.
			if end := stop(c, map[string]string{"when_done": "true"}); end.Type != protocol.TypeResult {
				t.Fatalf("when done: %+v", end)
			}
			if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Code != protocol.CodeStopping {
				t.Fatalf("a new command while stopping: %+v", end)
			}
			if s.stopped() {
				t.Fatal("stopped with a job waiting")
			}
			c.control(protocol.ControlCancel, map[string]string{"id": parked})
			stops(t, s, done)
		}},
		step{"a daemon told to stop when done waits for a read in flight, and force stops with a job running", func(t *testing.T) {
			for _, mode := range []string{"when_done", "force"} {
				release := make(chan struct{})
				cfg := testConfig(t, blocking, readUntil(release))
				own, done := serving(t, cfg)
				waitForSocket(t, cfg.Home)
				c := dialSocket(t, cfg.Home)
				if mode == "force" {
					c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
					if end := stop(c, map[string]string{"force": "true"}); end.Type != protocol.TypeResult {
						t.Fatalf("force: %+v", end)
					}
					stops(t, own, done)
					continue
				}
				p := c.start(protocol.CommandRequest{Command: "test.read"})
				wait.Until(t, "the read in flight", func() bool { return own.inFlight() == 1 })
				if end := stop(c, map[string]string{"when_done": "true"}); end.Type != protocol.TypeResult || own.stopped() {
					t.Fatalf("when done with a read in flight: %+v", end)
				}
				close(release)
				if end := p.end(); end.Type != protocol.TypeResult {
					t.Fatalf("the read: %+v", end)
				}
				stops(t, own, done)
			}
		}},
	)
}
