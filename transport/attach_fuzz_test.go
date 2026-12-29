// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package transport

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// Whatever job a client that is not the owner's attaches to, and whatever the presence ask
// carries, it is shown no presence ask.
func FuzzAttach(f *testing.F) {
	f.Add("", []byte(`{"op":"sign","payload":"dG8gc2lnbg=="}`))
	f.Add("no such job", []byte(`{}`))
	f.Fuzz(func(t *testing.T, id string, report []byte) {
		if !json.Valid(report) {
			t.Skip()
		}
		s := newTestServer(t, commands.Spec{
			Command: protocol.Command{Name: "test.sign", Title: "Sign", Group: "Test", Class: protocol.ClassChange},
			Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
				o, ok := sink.(commands.Owner)
				if !ok {
					return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "no owner")
				}
				a, err := o.AskOwner(ctx, protocol.Ask{Kind: protocol.KindPresence, Report: report})
				return commands.Result{Answer: a.Text}, err
			},
		})
		agent := dial(t, s)
		p := agent.start(protocol.CommandRequest{Command: "test.sign"})
		job := p.jobID()
		if id == "" {
			id = job
		}
		other := dial(t, s)
		attached := other.start(protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}})
		if id == job {
			j := s.jobs.get(job)
			wait.Until(t, "the attaching client to watch", func() bool {
				j.mu.Lock()
				defer j.mu.Unlock()
				return len(j.watchers) == 2
			})
		}
		app := dialOwner(t, s)
		app.answer = func(protocol.Ask) (protocol.Answer, bool) { return protocol.Answer{Text: "signed"}, true }
		app.control(protocol.ControlAttach, map[string]string{"id": job})
		p.end()
		attached.end()
		for _, c := range []*testClient{agent, other} {
			for _, e := range c.sessionEvents(attached.session) {
				if e.Type == protocol.TypeAsk {
					t.Fatalf("a client not the owner's was shown %+v", e)
				}
			}
		}
	})
}
