// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
)

// ownerAsking puts a setup question to the owner and answers with the owner's answer.
var ownerAsking = commands.Spec{
	Command: protocol.Command{Name: "test.owner", Title: "Owner", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		owner, ok := sink.(commands.Owner)
		if !ok {
			return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
		}
		a, err := owner.AskOwner(ctx, protocol.Ask{Kind: protocol.KindSetup, Text: "Use it here?",
			Options: []string{protocol.AnswerUse, protocol.AnswerKeep}, Report: json.RawMessage(`{"kind":"list"}`)})
		if err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: a.Text + " " + strings.Join(a.LeaveOff, ",")}, nil
	},
}

const privateWords = "abacus-gravy-unruly-pellet-scenic-ladle"

// ownerTelling tells the owner a code, then answers a value for the submitter alone.
var ownerTelling = commands.Spec{
	Command: protocol.Command{Name: "test.tell", Title: "Tell", Group: "Test", Class: protocol.ClassChange},
	Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
		owner, ok := sink.(commands.Owner)
		if !ok {
			return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
		}
		if err := owner.TellOwner(ctx, "Scan the code", map[string]string{"code": "OWSETUP:secret-code"}); err != nil {
			return commands.Result{}, err
		}
		return commands.Result{Answer: "Write down " + privateWords, Payload: map[string]string{"passphrase": privateWords},
			Private: []string{privateWords}}, nil
	},
}

func ownerServer(t *testing.T, verdicts ...bool) *Server {
	t.Helper()
	cfg := testConfig(t, ownerAsking, ownerTelling)
	cfg.Platform = platform.Services{Peers: &fake.Peers{Verdicts: verdicts}}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	askByHand(s) // a question waits for its answer, however slow the machine
	return s
}

func asksOf(c *testClient) []protocol.Ask {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.Ask(nil), c.asks...)
}

var useLeavingOff = answering(func(q protocol.Ask) (protocol.Answer, bool) {
	return protocol.Answer{Text: protocol.AnswerUse, LeaveOff: []string{"bo@example.org"}}, q.Kind == protocol.KindSetup
})

// A setup question an agent's command puts goes to Outwright's own app, never to the agent, and
// the answer comes back whole.
func TestASetupQuestionGoesToTheOwnersAppNeverToTheAgent(t *testing.T) {
	s := ownerServer(t, true, false) // the app first, then the agent
	app := dial(t, s, useLeavingOff)
	agent := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerKeep}, true }))
	_, end := agent.run(protocol.CommandRequest{Command: "test.owner"})
	if end.Type != protocol.TypeResult || end.Answer != "use bo@example.org" {
		t.Fatalf("got %+v", end)
	}
	if n := len(asksOf(agent)); n != 0 {
		t.Errorf("the agent was asked %d times", n)
	}
	if asks := asksOf(app); len(asks) != 1 || asks[0].Kind != protocol.KindSetup || len(asks[0].Report) == 0 {
		t.Errorf("the app was asked %+v", asks)
	}
}

// The terminal that started the command, which said it can ask the owner, is asked.
func TestASetupQuestionGoesToTheTerminalThatStartedIt(t *testing.T) {
	s := ownerServer(t, false)
	cli := dial(t, s, useLeavingOff)
	req := protocol.CommandRequest{Command: "test.owner", ExpectOwner: true}
	if _, end := cli.run(req); end.Type != protocol.TypeResult || end.Answer != "use bo@example.org" {
		t.Fatalf("got %+v", end)
	}
}

// With nobody to ask, the question waits: a client that is not Outwright's own attaching is shown
// it but never asked; the owner's app attaching answers it.
func TestAWaitingSetupQuestionIsAnsweredOnlyByTheOwner(t *testing.T) {
	s := ownerServer(t, false, false, true)
	agent := dial(t, s)
	p := agent.start(protocol.CommandRequest{Command: "test.owner"})
	id := p.jobID()
	wait.Until(t, "the job to wait", func() bool { return stateOf(t, agent, id) == StateWaiting })
	other := dial(t, s, answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: protocol.AnswerKeep}, true }))
	watching := other.start(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	wait.Until(t, "the recap", func() bool { return len(other.sessionEvents(watching.session)) > 0 })
	app := dial(t, s, useLeavingOff)
	_, end := app.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	if end.Type != protocol.TypeResult || end.Answer != "use bo@example.org" {
		t.Fatalf("got %+v", end)
	}
	if n := len(asksOf(other)); n != 0 {
		t.Errorf("a client not the owner's was asked %d times", n)
	}
}

// A setup question the terminal that started the command did not answer at once (it said it can
// ask the owner) is answered by that terminal when it attaches; a client that did not start it,
// or one that started it without saying so, never is.
func TestTheTerminalThatStartedASetupQuestionAnswersItOnAttach(t *testing.T) {
	s := ownerServer(t, false, false, false)
	var mu sync.Mutex
	first := true
	cli := dial(t, s, answering(func(q protocol.Ask) (protocol.Answer, bool) {
		mu.Lock()
		defer mu.Unlock()
		if first {
			first = false
			return protocol.Answer{}, false
		}
		return protocol.Answer{Text: protocol.AnswerUse}, q.Kind == protocol.KindSetup
	}))
	p := cli.start(protocol.CommandRequest{Command: "test.owner", ExpectOwner: true})
	id := p.jobID()
	wait.Until(t, "the job to wait", func() bool { return stateOf(t, cli, id) == StateWaiting })
	_, end := cli.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
	if end.Type != protocol.TypeResult || !strings.HasPrefix(end.Answer, "use") {
		t.Fatalf("got %+v", end)
	}

	// An agent that started one without expect_owner is shown it on attach, never asked.
	agent := dial(t, s, useLeavingOff)
	q := agent.start(protocol.CommandRequest{Command: "test.owner"})
	other := q.jobID()
	wait.Until(t, "the job to wait", func() bool { return stateOf(t, agent, other) == StateWaiting })
	watching := agent.start(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": other}})
	wait.Until(t, "the recap", func() bool { return len(agent.sessionEvents(watching.session)) > 0 })
	// An ask would have been put on the agent's connection right after the recap.
	if got := stateOf(t, agent, other); got != StateWaiting {
		t.Fatalf("the job is %q", got)
	}
	if n := len(asksOf(agent)); n != 0 {
		t.Errorf("the agent was asked %d times", n)
	}
}

// What the owner is told reaches the terminal that started the command; it and the value meant for
// that client alone are in no replay of the job.
func TestTheOwnerAloneIsToldAndSeesWhatIsPrivate(t *testing.T) {
	s := ownerServer(t, false, false)
	cli := dial(t, s)
	evs, end := cli.run(protocol.CommandRequest{Command: "test.tell", ExpectOwner: true})
	if end.Type != protocol.TypeResult || !strings.Contains(end.Answer, privateWords) || !strings.Contains(string(end.Payload), privateWords) {
		t.Fatalf("got %+v", end)
	}
	told := false
	for _, e := range evs {
		told = told || e.Type == protocol.TypeProgress && e.Note == "Scan the code" && strings.Contains(string(e.Payload), "OWSETUP:secret-code")
	}
	if !told {
		t.Errorf("not told: %+v", evs)
	}
	later := dial(t, s)
	replay, last := later.run(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": end.JobID}})
	for _, e := range append(replay, last) {
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), privateWords) || strings.Contains(string(b), "OWSETUP") {
			t.Errorf("the replay carries it: %s", b)
		}
	}
}

// An agent's command with nobody to tell is owner_needed.
func TestNobodyToTellIsOwnerNeeded(t *testing.T) {
	s := ownerServer(t, false)
	if _, end := dial(t, s).run(protocol.CommandRequest{Command: "test.tell"}); end.Code != protocol.CodeOwnerNeeded {
		t.Fatalf("got %+v", end)
	}
}
