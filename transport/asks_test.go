// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// signs is a command that asks the owner's app to sign and answers with what it was given.
func signs(name string, forOwnerOnly bool) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Sign", Group: "Test", Class: protocol.ClassChange, NotForAgents: forOwnerOnly},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			o, ok := sink.(commands.Owner)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
			}
			a, err := o.AskOwner(ctx, protocol.Ask{Kind: protocol.KindPresence, Text: "Sign", Report: json.RawMessage(`{"payload":"to sign"}`)})
			return commands.Result{Answer: a.Text}, err
		},
	}
}

func saying(text string) clientOpt {
	return answering(func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: text}, true })
}

func presenceAsks(c *testClient) int {
	return len(slices.DeleteFunc(asksOf(c), func(q protocol.Ask) bool { return q.Kind != protocol.KindPresence }))
}

// The presence ask is the owner's app's alone: a signature an agent gives is never taken.
func TestThePresenceAskIsTheOwnersAppsAlone(t *testing.T) {
	s := newTestServer(t, signs("test.sign", false), signs("test.own_sign", true))

	scenario(t,
		step{"an agent that submits and attaches is not asked, and the owner's app attaching is", func(t *testing.T) {
			agent := dial(t, s, saying("forged"))
			p := agent.start(protocol.CommandRequest{Command: "test.sign", ExpectOwner: true})
			id := p.jobID()
			other := dial(t, s, saying("forged too"))
			attached := other.start(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
			// The attaching client has had its recap once it watches the job.
			j := s.jobs.get(id)
			wait.Until(t, "the attaching client to watch", func() bool {
				j.mu.Lock()
				defer j.mu.Unlock()
				return len(j.watchers) == 2
			})
			app := dialOwner(t, s)
			app.answer = func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "signed"}, true }
			app.control(protocol.ControlAttach, map[string]string{"id": id})
			if end := p.end(); end.Answer != "signed" || presenceAsks(agent) != 0 || presenceAsks(other) != 0 {
				t.Fatalf("got %+v, the agents were asked %d and %d times", end, presenceAsks(agent), presenceAsks(other))
			}
			attached.end()
			// Nor is the question, with what is to be signed, recapped to them.
			for _, c := range []*testClient{agent, other} {
				for _, e := range c.sessionEvents(attached.session) {
					if e.Type == protocol.TypeAsk || len(e.Payload) > 0 && strings.Contains(string(e.Payload), "to sign") {
						t.Fatalf("a client not the owner's received %+v", e)
					}
				}
			}
		}},
		step{"with the owner's app connected it alone is asked, and a command for the owner alone is refused to an agent", func(t *testing.T) {
			app := dialOwner(t, s)
			app.answer = func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "signed"}, true }
			agent := dial(t, s, saying("forged"))
			if _, end := agent.run(protocol.CommandRequest{Command: "test.sign", ExpectOwner: true}); end.Answer != "signed" || presenceAsks(agent) != 0 {
				t.Fatalf("got %+v", end)
			}
			if _, end := agent.run(protocol.CommandRequest{Command: "test.own_sign", ExpectOwner: true}); end.Code != protocol.CodeRefused {
				t.Fatalf("an agent ran the owner's command: %+v", end)
			}
			if _, end := app.run(protocol.CommandRequest{Command: "test.own_sign"}); end.Answer != "signed" {
				t.Fatalf("the app got %+v", end)
			}
		}},
	)
}
