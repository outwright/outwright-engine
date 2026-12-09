// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// A send that went out is done, even when a cancel arrived while it was finishing.
func TestAResultAfterACancelIsDone(t *testing.T) {
	release := make(chan struct{})
	stubborn := commands.Spec{
		Command: protocol.Command{Name: "test.stubborn", Title: "Stubborn", Group: "Test", Class: protocol.ClassChange},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			<-release
			return commands.Result{Answer: "sent"}, nil
		},
	}
	s := newTestServer(t, stubborn)
	a, b := dial(t, s), dial(t, s)
	p := a.start(protocol.CommandRequest{Command: "test.stubborn"})
	var id string
	wait.Until(t, "the job", func() bool {
		for _, j := range jobsOf(t, b) {
			id = j.ID
		}
		return id != ""
	})
	cancelled := make(chan struct{})
	go func() {
		b.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}})
		close(cancelled)
	}()
	wait.Until(t, "the cancel to land", func() bool {
		j := s.jobs.get(id)
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.cancelled
	})
	close(release)
	<-cancelled
	if end := p.end(); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	if got := stateOf(t, b, id); got != StateDone {
		t.Fatalf("a job that finished is %q", got)
	}
}

func TestASubmitterThatCannotAnswerIsNotAsked(t *testing.T) {
	s := newTestServer(t, asking)
	c := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "Inbox"}, true }))
	id := c.start(protocol.CommandRequest{Command: "test.ask"}).jobID() // no expect_owner
	wait.Until(t, "the job to park", func() bool { return stateOf(t, c, id) == StateWaiting })
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.asks) != 0 {
		t.Fatalf("a client that said it cannot ask the owner was asked: %+v", c.asks)
	}
}

func TestASubmitterThatCanAnswerIsAsked(t *testing.T) {
	s := newTestServer(t, asking)
	c := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "Inbox"}, true }))
	if _, end := c.run(protocol.CommandRequest{Command: "test.ask", ExpectOwner: true}); end.Answer != "Inbox" {
		t.Fatalf("got %+v", end)
	}
}

func TestAnAlertThatCannotShowIsOwnerNeeded(t *testing.T) {
	f := newGate(t)
	f.alert.Err = errors.New("no one is logged in to the screen")
	if _, end := dial(t, f.s).run(sendIn("a1")); end.Code != protocol.CodeOwnerNeeded {
		t.Fatalf("got %+v", end)
	}
}

func TestJobBroadcastSaysWhenWaitingEnds(t *testing.T) {
	s := newTestServer(t, asking)
	in := dial(t, s, withBroadcasts())
	id := in.start(protocol.CommandRequest{Command: "test.ask"}).jobID()
	wait.Until(t, "the job to park", func() bool { return stateOf(t, in, id) == StateWaiting })
	helper := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "Inbox"}, true }))
	helper.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	var events []string
	wait.Until(t, "the job's events", func() bool {
		events = nil
		for _, e := range in.gotBroadcasts() {
			var p jobPayload
			if e.Type == protocol.TypeJob && json.Unmarshal(e.Payload, &p) == nil && p.Job == id {
				events = append(events, p.Event)
			}
		}
		return slices.Contains(events, jobEnded)
	})
	if !slices.Equal(events, []string{jobStarted, jobWaiting, jobResumed, jobEnded}) {
		t.Fatalf("job broadcasts %v", events)
	}
}

func TestDebugLinesStayOutOfTheLogsBroadcast(t *testing.T) {
	cfg := testConfig(t)
	cfg.Log = slog.New(slog.NewTextHandler(discard{}, &slog.HandlerOptions{Level: slog.LevelInfo}))
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.log.Debug("hidden")
	s.log.Info("shown")
	var msgs []string
	for _, l := range s.feed.tail() {
		msgs = append(msgs, l.Msg)
	}
	if slices.Contains(msgs, "hidden") || !slices.Contains(msgs, "shown") {
		t.Fatalf("feed %v: the broadcast carries exactly the log file's lines", msgs)
	}
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

// A short secret is hidden where it is a whole value, and leaves the words around it alone; a
// longer one is hidden wherever it is.
func TestAShortSecretIsHiddenOnlyAsAWholeValue(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{"password": "e", "note": "the very best", "list": []string{"e", "seen"}})
	e := scrubEvent(protocol.Event{Msg: "e", Answer: "kept the account", Payload: payload}, secretValues(
		commands.Spec{Command: protocol.Command{Params: []protocol.Param{{Name: "password", Secret: true}}}},
		commands.Request{Params: map[string]string{"password": "e"}}))
	var got map[string]any
	if err := json.Unmarshal(e.Payload, &got); err != nil {
		t.Fatalf("the payload no longer reads: %v", err)
	}
	if e.Msg != hidden || e.Answer != "kept the account" || got["password"] != hidden || got["note"] != "the very best" {
		t.Errorf("event %+v, payload %v", e, got)
	}
	if list, _ := got["list"].([]any); len(list) != 2 || list[0] != hidden || list[1] != "seen" {
		t.Errorf("list %v", got["list"])
	}
	long := scrubAsk(protocol.Ask{Text: "Use hunter2x now?"}, []string{"hunter2x"})
	if long.Text != "Use "+hidden+" now?" {
		t.Errorf("a long secret inside a text stays: %q", long.Text)
	}
}
