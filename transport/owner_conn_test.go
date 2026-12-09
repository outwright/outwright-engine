// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// runMeta submits a command with the prompt's _meta set and answers its terminal event.
func (c *testClient) runMeta(req protocol.CommandRequest, meta map[string]any) protocol.Event {
	c.t.Helper()
	b, _ := json.Marshal(req)
	ctx := wait.Context(c.t)
	sess, err := c.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: "/", McpServers: []acp.McpServer{}})
	if err != nil {
		c.t.Fatalf("new session: %v", err)
	}
	if _, err := c.conn.Prompt(ctx, acp.PromptRequest{SessionId: sess.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(string(b))}, Meta: meta}); err != nil {
		c.t.Fatalf("prompt %s: %v", req.Command, err)
	}
	evs := c.sessionEvents(sess.SessionId)
	if len(evs) == 0 || !protocol.Terminal(evs[len(evs)-1]) {
		c.t.Fatalf("%s: no terminal event in %+v", req.Command, evs)
	}
	return evs[len(evs)-1]
}

func dialOwner(t *testing.T, s *Server) *testClient {
	t.Helper()
	return dialConn(t, s.OwnerPipe(context.Background()))
}

var chosen = map[string]any{protocol.MetaChosen: true}

// addForced adds a send whose Prepare says it must be asked about, counting its runs.
func addForced(f *gateFixture) {
	f.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.plain", Title: "Send plain", Group: "Test", Class: protocol.ClassSend,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		Prepare: func(context.Context, commands.Request) (any, error) { return forcedAsk(true), nil },
		Confirm: func(commands.Request) protocol.Ask {
			return protocol.Ask{Text: "Send it unencrypted?", Report: json.RawMessage(`{"unencrypted":true}`)}
		},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			f.sender.sent.Add(1)
			return commands.Result{Answer: "Sent."}, nil
		},
	})
}

// addConfirmer adds a change that asks the owner's consent while it runs, as an account add asks
// about servers outside the address's domain.
func addConfirmer(f *gateFixture) {
	f.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.consent", Title: "Consent", Group: "Test", Class: protocol.ClassChange},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			conf, ok := sink.(commands.Confirmer)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no confirmer")
			}
			if err := conf.Confirm(ctx, protocol.Ask{Text: "Send the password there?", Report: json.RawMessage(`{"hosts":["elsewhere.example.org"]}`)}); err != nil {
				return commands.Result{}, err
			}
			f.sender.sent.Add(1)
			return commands.Result{Answer: "Consented."}, nil
		},
	})
}

func TestOwnerSendsWithoutAsking(t *testing.T) {
	f := newGate(t)
	_, end := dialOwner(t, f.s).run(sendIn("a1"))
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, sent %d, asked %d", end, f.sender.sent.Load(), len(f.alert.Calls()))
	}
}

func TestOwnerChangesAccountsWithoutAsking(t *testing.T) {
	f := newGate(t)
	_, end := dialOwner(t, f.s).run(protocol.CommandRequest{Command: "test.account"})
	if end.Type != protocol.TypeResult || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, asked %d", end, len(f.alert.Calls()))
	}
}

func TestOwnerIgnoresNever(t *testing.T) {
	f := newGate(t)
	_ = f.rules.SetRule("a1", "send", "never")
	_, end := dialOwner(t, f.s).run(sendIn("a1"))
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("got %+v", end)
	}
}

func TestOwnerForcedAskIsOwnerChoice(t *testing.T) {
	f := newGate(t)
	addForced(f)
	_, end := dialOwner(t, f.s).run(protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}})
	if end.Code != protocol.CodeOwnerChoice || end.Msg != "Send it unencrypted?" || string(end.Payload) != `{"unencrypted":true}` {
		t.Fatalf("got %+v", end)
	}
	if f.sender.sent.Load() != 0 || len(f.alert.Calls()) != 0 {
		t.Fatalf("sent %d, asked %d", f.sender.sent.Load(), len(f.alert.Calls()))
	}
}

func TestOwnerChosenRuns(t *testing.T) {
	f := newGate(t)
	addForced(f)
	end := dialOwner(t, f.s).runMeta(protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}, chosen)
	if end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 || len(f.alert.Calls()) != 0 {
		t.Fatalf("got %+v, sent %d", end, f.sender.sent.Load())
	}
}

func TestOwnerConfirmerIsOwnerChoice(t *testing.T) {
	f := newGate(t)
	addConfirmer(f)
	c := dialOwner(t, f.s)
	_, end := c.run(protocol.CommandRequest{Command: "test.consent"})
	if end.Code != protocol.CodeOwnerChoice || string(end.Payload) != `{"hosts":["elsewhere.example.org"]}` || f.sender.sent.Load() != 0 {
		t.Fatalf("got %+v", end)
	}
	if end := c.runMeta(protocol.CommandRequest{Command: "test.consent"}, chosen); end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("chosen: got %+v", end)
	}
	if len(f.alert.Calls()) != 0 {
		t.Fatalf("asked %d", len(f.alert.Calls()))
	}
}

func TestChosenFromSocketIsIgnored(t *testing.T) {
	f := newGate(t)
	addForced(f)
	f.alert.Allow = false
	c := dial(t, f.s)
	meta := map[string]any{protocol.MetaChosen: true, "ow_owner": true}
	if end := c.runMeta(sendIn("a1"), meta); end.Code != protocol.CodeDeclined || f.sender.sent.Load() != 0 {
		t.Fatalf("send: got %+v", end)
	}
	if end := c.runMeta(protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}, meta); end.Code != protocol.CodeDeclined {
		t.Fatalf("forced: got %+v", end)
	}
	if n := len(f.alert.Calls()); n != 2 {
		t.Fatalf("asked %d, want 2", n)
	}
}

func TestPipeStaysGated(t *testing.T) {
	f := newGate(t)
	f.alert.Allow = false
	c := dial(t, f.s)
	if _, end := c.run(sendIn("a1")); end.Code != protocol.CodeDeclined {
		t.Fatalf("send: got %+v", end)
	}
	if _, end := c.run(protocol.CommandRequest{Command: "test.account"}); end.Code != protocol.CodeDeclined {
		t.Fatalf("accounts: got %+v", end)
	}
	_ = f.rules.SetRule("a1", "send", "never")
	if _, end := c.run(sendIn("a1")); end.Code != protocol.CodeRefused {
		t.Fatalf("never: got %+v", end)
	}
}

// The owner's connection is a way to the owner: a command's questions for the owner (a setup
// import's list) are put to it though it never said expect_owner.
func TestOwnerGetsTheOwnersQuestions(t *testing.T) {
	f := newGate(t)
	f.s.cfg.Registry.Add(commands.Spec{
		Command: protocol.Command{Name: "test.question", Title: "Question", Group: "Test", Class: protocol.ClassChange},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			o, ok := sink.(commands.Owner)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
			}
			a, err := o.AskOwner(ctx, protocol.Ask{Text: "Which?", Options: []string{"this", "that"}})
			if err != nil {
				return commands.Result{}, err
			}
			return commands.Result{Answer: a.Text}, nil
		},
	})
	c := dialConn(t, f.s.OwnerPipe(context.Background()), answering(func(protocol.Ask) (protocol.Answer, bool) {
		return protocol.Answer{Text: "that"}, true
	}))
	_, end := c.run(protocol.CommandRequest{Command: "test.question"})
	if end.Type != protocol.TypeResult || end.Answer != "that" {
		t.Fatalf("got %+v", end)
	}
}
