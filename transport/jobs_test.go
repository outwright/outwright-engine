// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// blocking is a change command that says it started and then runs until it is cancelled.
var blocking = commands.Spec{
	Command: protocol.Command{Name: "test.block", Title: "Block", Group: "Test", Class: protocol.ClassChange,
		Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		sink.Progress("started")
		<-ctx.Done()
		return commands.Result{}, ctx.Err()
	},
}

// asking is a change command that puts an ordinary question and answers with the reply.
var asking = commands.Spec{
	Command: protocol.Command{Name: "test.ask", Title: "Ask", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		sink.Progress("asking")
		a, err := sink.Ask(ctx, protocol.Ask{Text: "Which folder?", Options: []string{"Inbox", "Archive"}})
		if err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: a.Text}, nil
	},
}

func jobsOf(t *testing.T, c *testClient) []Snapshot {
	t.Helper()
	_, end := c.run(protocol.CommandRequest{Command: protocol.ControlJobs})
	var p struct {
		Jobs []Snapshot `json:"jobs"`
	}
	if err := json.Unmarshal(end.Payload, &p); err != nil {
		t.Fatalf("jobs payload %s: %v", end.Payload, err)
	}
	return p.Jobs
}

func stateOf(t *testing.T, c *testClient, id string) JobState {
	t.Helper()
	for _, j := range jobsOf(t, c) {
		if j.ID == id {
			return j.State
		}
	}
	return ""
}

func TestJobsListsRunningAndParked(t *testing.T) {
	s := newTestServer(t, blocking, asking)
	c := dial(t, s) // answers no question: refuses it, so the asking job parks
	running := c.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	parked := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the asking job to park", func() bool { return stateOf(t, c, parked) == StateWaiting })
	if got := stateOf(t, c, running); got != StateRunning {
		t.Fatalf("running job is %q", got)
	}
	for _, j := range jobsOf(t, c) {
		if j.ID == parked && (j.Reason == "" || !j.Interactive) {
			t.Fatalf("parked job %+v", j)
		}
	}
}

func TestReadIsNotAJob(t *testing.T) {
	c := dial(t, newTestServer(t))
	c.run(protocol.CommandRequest{Command: "about"})
	if jobs := jobsOf(t, c); len(jobs) != 0 {
		t.Fatalf("a read is not a job: %+v", jobs)
	}
}

func TestAttachToInteractiveIsNotAttachable(t *testing.T) {
	s := newTestServer(t, blocking)
	a, b := dial(t, s), dial(t, s)
	id := a.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	_, end := b.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	if end.Code != protocol.CodeNotAttachable {
		t.Fatalf("got %+v", end)
	}
}

func TestAttachToParkedJobAnswersTheQuestion(t *testing.T) {
	s := newTestServer(t, asking)
	a := dial(t, s)
	p := a.start(protocol.CommandRequest{Command: "test.ask"})
	id := p.jobID()
	wait.Until(t, "the job to park", func() bool { return stateOf(t, a, id) == StateWaiting })
	b := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "Archive"}, true }))
	evs, end := b.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	if end.Type != protocol.TypeResult || end.Answer != "Archive" || end.JobID != id {
		t.Fatalf("got %+v", end)
	}
	if !slices.ContainsFunc(evs, func(e protocol.Event) bool { return e.Type == protocol.TypeAsk && e.Question == "Which folder?" }) {
		t.Fatalf("no ask recap in %+v", evs)
	}
	if got := p.end(); got.Answer != "Archive" {
		t.Fatalf("the submitter got %+v", got)
	}
}

func TestCancelAnswersSnapshot(t *testing.T) {
	s := newTestServer(t, blocking)
	a, b := dial(t, s), dial(t, s)
	p := a.start(protocol.CommandRequest{Command: "test.block"})
	id := p.jobID()
	_, end := b.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}})
	var snap Snapshot
	if err := json.Unmarshal(end.Payload, &snap); err != nil || snap.ID != id || snap.State != StateCancelled {
		t.Fatalf("got %s (%v)", end.Payload, err)
	}
	if got := p.end(); got.Code != protocol.FailedCode("test.block") {
		t.Fatalf("the submitter got %+v", got)
	}
}

func TestLeaveCancelsOnlyThisConnectionsJobs(t *testing.T) {
	s := newTestServer(t, blocking)
	a, b := dial(t, s), dial(t, s)
	mine := a.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	theirs := b.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	_, end := a.run(protocol.CommandRequest{Command: protocol.ControlLeave})
	var p struct {
		Cancelled []string `json:"cancelled"`
	}
	if err := json.Unmarshal(end.Payload, &p); err != nil || !slices.Equal(p.Cancelled, []string{mine}) {
		t.Fatalf("got %s (%v)", end.Payload, err)
	}
	wait.Until(t, "the job to end", func() bool { return stateOf(t, b, mine) == StateCancelled })
	if got := stateOf(t, b, theirs); got != StateRunning {
		t.Fatalf("the other connection's job is %q", got)
	}
}

func TestDisconnectCancelsInteractiveJobs(t *testing.T) {
	s := newTestServer(t, blocking, asking)
	a, b := dial(t, s), dial(t, s)
	running := a.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	parked := a.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the job to park", func() bool { return stateOf(t, b, parked) == StateWaiting })
	_ = a.nc.Close()
	wait.Until(t, "both jobs to be cancelled", func() bool {
		return stateOf(t, b, running) == StateCancelled && stateOf(t, b, parked) == StateCancelled
	})
}

func TestUnknownJobIsUnknownJob(t *testing.T) {
	c := dial(t, newTestServer(t))
	for _, name := range []string{protocol.ControlAttach, protocol.ControlCancel} {
		if _, end := c.run(protocol.CommandRequest{Command: name, Params: map[string]string{"id": "nope"}}); end.Code != protocol.CodeUnknownJob {
			t.Errorf("%s: got %+v", name, end)
		}
	}
	if _, end := c.run(protocol.CommandRequest{Command: "daemon.reboot"}); end.Code != protocol.CodeUnknownCommand {
		t.Errorf("an unknown control: got %+v", end)
	}
}

func TestFinishedJobsAreEvicted(t *testing.T) {
	tb := newTable()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	tb.now = func() time.Time { return now }
	old := tb.add("test.x", true, nil)
	tb.finish(old, StateDone)
	now = now.Add(11 * time.Minute)
	recent := tb.add("test.x", true, nil)
	tb.finish(recent, StateDone)
	running := tb.add("test.x", true, nil)
	tb.evict()
	if tb.get(old.id) != nil || tb.get(recent.id) == nil || tb.get(running.id) == nil {
		t.Fatal("only a finished job older than ten minutes goes")
	}
	for range maxFinished + 5 {
		tb.finish(tb.add("test.x", true, nil), StateDone)
	}
	tb.evict()
	if n := tb.finishedCount(); n != maxFinished {
		t.Fatalf("%d finished jobs held, want %d", n, maxFinished)
	}
	if tb.get(running.id) == nil {
		t.Fatal("a running job is never evicted")
	}
}

func (t *table) finishedCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, j := range t.jobs {
		if j.finished() {
			n++
		}
	}
	return n
}
