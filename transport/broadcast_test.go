// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"encoding/json"
	"log/slog"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

func TestBroadcastOnlyToOptedIn(t *testing.T) {
	s := newTestServer(t)
	in, out := dial(t, s, withBroadcasts()), dial(t, s)
	s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: json.RawMessage(`{"account":"a1","added":["m1"]}`)})
	wait.Until(t, "the broadcast", func() bool {
		return slices.ContainsFunc(in.gotBroadcasts(), func(e protocol.Event) bool { return e.Type == protocol.TypeMail })
	})
	// The same connection order: a later event to out proves the broadcast would have arrived.
	out.run(protocol.CommandRequest{Command: "about"})
	if len(out.gotBroadcasts()) != 0 {
		t.Fatalf("a client that did not opt in got %+v", out.gotBroadcasts())
	}
}

func TestBroadcastCarriesNoJobID(t *testing.T) {
	s := newTestServer(t, blocking)
	in := dial(t, s, withBroadcasts())
	s.Broadcast(protocol.Event{Type: protocol.TypeMail, JobID: "leaked", Payload: json.RawMessage(`{}`)})
	in.start(protocol.CommandRequest{Command: "test.block"}).jobID()
	wait.Until(t, "two broadcasts", func() bool {
		n := 0
		for _, e := range in.gotBroadcasts() {
			if e.Type == protocol.TypeMail || e.Type == protocol.TypeJob {
				n++
			}
		}
		return n >= 2
	})
	for _, e := range in.gotBroadcasts() {
		if e.JobID != "" {
			t.Fatalf("a broadcast with a job id: %+v", e)
		}
	}
}

func TestJobBroadcastHasNoParams(t *testing.T) {
	s := newTestServer(t, blocking)
	in := dial(t, s, withBroadcasts())
	p := in.start(protocol.CommandRequest{Command: "test.block", Params: map[string]string{"account": "a-secret-1"}})
	id := p.jobID()
	in.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}})
	p.end()
	var started, ended bool
	wait.Until(t, "the job's start and end", func() bool {
		started, ended = false, false
		for _, e := range in.gotBroadcasts() {
			if e.Type != protocol.TypeJob {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal(e.Payload, &m); err != nil {
				t.Fatal(err)
			}
			if _, has := m["params"]; has || slices.Contains(mapValues(m), "a-secret-1") {
				t.Fatalf("a job broadcast with params: %s", e.Payload)
			}
			if m["job"] != id {
				continue
			}
			started = started || m["event"] == "started"
			ended = ended || (m["event"] == "ended" && m["outcome"] == "cancelled")
		}
		return started && ended
	})
}

func mapValues(m map[string]any) []any {
	var vs []any
	for _, v := range m {
		vs = append(vs, v)
	}
	return vs
}

func TestLogsBroadcastStartsWithTail(t *testing.T) {
	cfg := testConfig(t)
	cfg.Log = slog.New(slog.NewTextHandler(discard{}, nil)) // a log file at Info, as the daemon's
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.log.Info("before", "job", "j0")
	in := dial(t, s, withBroadcasts())
	wait.Until(t, "the logs tail", func() bool {
		for _, e := range in.gotBroadcasts() {
			if e.Type == protocol.TypeLogs {
				var p logsPayload
				_ = json.Unmarshal(e.Payload, &p)
				return p.Tail && slices.ContainsFunc(p.Lines, func(l logLine) bool { return l.Msg == "before" && l.Job == "j0" })
			}
		}
		return false
	})
	s.log.Info("after")
	wait.Until(t, "a live log line", func() bool {
		for _, e := range in.gotBroadcasts() {
			var p logsPayload
			_ = json.Unmarshal(e.Payload, &p)
			if e.Type == protocol.TypeLogs && !p.Tail && slices.ContainsFunc(p.Lines, func(l logLine) bool { return l.Msg == "after" }) {
				return true
			}
		}
		return false
	})
}

// A sticky broadcast's last event per key is sent to a client that subscribes later, after the
// log's tail; a key dropped is not.
func TestASubscriberIsSentTheLastStickyBroadcasts(t *testing.T) {
	s := newTestServer(t)
	sync := func(account, state string) protocol.Event {
		return protocol.Event{Type: protocol.TypeSync, Payload: json.RawMessage(`{"account":"` + account + `","state":"` + state + `","pending":0}`)}
	}
	s.BroadcastSticky("a1", sync("a1", "syncing"))
	s.BroadcastSticky("a1", sync("a1", "synced"))
	s.BroadcastSticky("a2", sync("a2", "offline"))
	s.BroadcastSticky("a3", sync("a3", "error"))
	s.DropSticky("a3")
	in := dial(t, s, withBroadcasts())
	var got []string
	wait.Until(t, "the sync states", func() bool {
		got = nil
		for _, e := range in.gotBroadcasts() {
			if e.Type == protocol.TypeSync {
				got = append(got, string(e.Payload))
			}
		}
		return len(got) >= 2
	})
	in.run(protocol.CommandRequest{Command: "about"})
	got = nil
	for _, e := range in.gotBroadcasts() {
		if e.Type == protocol.TypeSync {
			got = append(got, string(e.Payload))
		}
	}
	slices.Sort(got)
	want := []string{string(sync("a1", "synced").Payload), string(sync("a2", "offline").Payload)}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	first := in.gotBroadcasts()[0]
	if first.Type != protocol.TypeLogs {
		t.Errorf("the first broadcast is %s, not the log's tail", first.Type)
	}
}
