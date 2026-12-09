// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

func TestAListenerThatStopsReadingFreezesNothing(t *testing.T) {
	s := newTestServer(t)
	// A raw client: it opts in to broadcasts and never reads another byte.
	nc := s.Pipe(t.Context())
	t.Cleanup(func() { _ = nc.Close() })
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"_meta":{"ow_broadcasts":true}}}` + "\n"
	if _, err := nc.Write([]byte(init)); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(`{"pad":"` + strings.Repeat("x", 4096) + `"}`)
	wait.Returns(t, "broadcasting to a client that stopped reading", func() {
		for range 3000 {
			s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: payload})
		}
	})
	wait.Returns(t, "another client's command", func() {
		if _, end := dial(t, s).run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
			t.Errorf("got %+v", end)
		}
	})
}

func TestASubmitterThatStopsReadingFreezesNothing(t *testing.T) {
	chatty := commands.Spec{
		Command: protocol.Command{Name: "test.chatty", Title: "Chatty", Group: "Test", Class: protocol.ClassChange},
		Run: func(ctx context.Context, _ commands.Request, sink commands.Sink) (commands.Result, error) {
			note := strings.Repeat("n", 2048)
			// 16 MiB of notes: more than a connection may fall behind (maxQueued).
			for range 8000 {
				if ctx.Err() != nil {
					return commands.Result{}, ctx.Err()
				}
				sink.Progress(note)
			}
			// It ends only when cancelled: by its client's drop.
			<-ctx.Done()
			return commands.Result{}, ctx.Err()
		},
	}
	s := newTestServer(t, chatty)
	s.writeTimeout = 2 * wait.Limit // the client is dropped for falling behind, never for a slow write
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	slow := dial(t, s, stalled(stall))
	slow.start(protocol.CommandRequest{Command: "test.chatty"})
	other := dial(t, s)
	chattyIn := func(state JobState) func() bool {
		return func() bool {
			for _, j := range jobsOf(t, other) {
				if j.Command == "test.chatty" && j.State == state {
					return true
				}
			}
			return false
		}
	}
	wait.Until(t, "the stalled client's job to run", chattyIn(StateRunning))
	wait.Returns(t, "daemon.jobs while a submitter stalls", func() { jobsOf(t, other) })
	// The stalled client is dropped once it is too far behind, which cancels its job.
	wait.Until(t, "the stalled client's job to be cancelled", chattyIn(StateCancelled))
}
