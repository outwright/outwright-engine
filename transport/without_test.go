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
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// without is a client that opts in to broadcasts and says it wants none of types.
func without(types ...string) clientOpt {
	return func(_ *testClient, r *acp.InitializeRequest) {
		r.Meta = map[string]any{protocol.MetaBroadcasts: true, protocol.MetaWithout: types}
	}
}

// loggedServer is a server whose log goes to the feed, as the daemon's does.
func loggedServer(t *testing.T, extra ...commands.Spec) *Server {
	t.Helper()
	cfg := testConfig(t, extra...)
	cfg.Log = slog.New(slog.NewTextHandler(discard{}, nil))
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func types(evs []protocol.Event) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

// A client that says nothing of broadcasts it does not want (an older command line following
// logs) gets the log's tail, its live lines and the job broadcasts as before.
func TestOldClientStillGetsLogs(t *testing.T) {
	s := loggedServer(t, blocking)
	s.log.Info("before")
	old := dial(t, s, withBroadcasts())
	p := old.start(protocol.CommandRequest{Command: "test.block"})
	id := p.jobID()
	s.log.Info("after")
	old.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}})
	p.end()
	wait.Until(t, "the tail, a live line and the job's broadcasts", func() bool {
		tail, live, job := false, false, false
		for _, e := range old.gotBroadcasts() {
			switch e.Type {
			case protocol.TypeLogs:
				var lp logsPayload
				_ = json.Unmarshal(e.Payload, &lp)
				tail = tail || lp.Tail
				live = live || !lp.Tail && slices.ContainsFunc(lp.Lines, func(l logLine) bool { return l.Msg == "after" })
			case protocol.TypeJob:
				job = true
			}
		}
		return tail && live && job
	})
}

// A client that says it wants no job and no logs broadcasts gets neither, and every other
// broadcast as before.
func TestWithoutJobAndLogs(t *testing.T) {
	s := loggedServer(t, blocking)
	s.log.Info("before")
	quiet := dial(t, s, without(protocol.TypeJob, protocol.TypeLogs))
	p := quiet.start(protocol.CommandRequest{Command: "test.block"})
	id := p.jobID()
	s.log.Info("after")
	quiet.run(protocol.CommandRequest{Command: protocol.ControlCancel, Params: map[string]string{"id": id}})
	p.end()
	s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: json.RawMessage(`{"account":"a1"}`)})
	wait.Until(t, "the mail broadcast", func() bool {
		return slices.ContainsFunc(quiet.gotBroadcasts(), func(e protocol.Event) bool { return e.Type == protocol.TypeMail })
	})
	for _, e := range quiet.gotBroadcasts() {
		if e.Type == protocol.TypeJob || e.Type == protocol.TypeLogs {
			t.Fatalf("got %v, a client without job and logs", types(quiet.gotBroadcasts()))
		}
	}
}

// A client cannot leave out the broadcasts that keep its lists right: only job and logs are
// honoured.
func TestWithoutKeepsMail(t *testing.T) {
	s := newTestServer(t)
	c := dial(t, s, without(protocol.TypeMail, protocol.TypeSync))
	s.Broadcast(protocol.Event{Type: protocol.TypeMail, Payload: json.RawMessage(`{"account":"a1"}`)})
	wait.Until(t, "the mail broadcast", func() bool {
		return slices.ContainsFunc(c.gotBroadcasts(), func(e protocol.Event) bool { return e.Type == protocol.TypeMail })
	})
}

// A cancel that reaches the engine before its command has started still stops it.
func TestCancelBeforeTheCommandStarts(t *testing.T) {
	s := newTestServer(t)
	c := &conn{s: s}
	ctx, done := c.running("s1", context.Background())
	defer done()
	c.cancelSession("s2")
	ctx2, done2 := c.running("s2", context.Background())
	defer done2()
	if ctx.Err() != nil {
		t.Fatal("another session's cancel stopped this one")
	}
	if !errors.Is(ctx2.Err(), context.Canceled) {
		t.Fatal("a cancel that came first did not stop the command")
	}
}

// A cancel that comes after its command answered (it crossed the answer on the wire) ends no
// later command on the same session.
func TestALateCancelEndsNoLaterCommand(t *testing.T) {
	c := &conn{s: newTestServer(t)}
	_, done := c.running("s1", context.Background())
	done()
	c.cancelSession("s1")
	ctx, done2 := c.running("s1", context.Background())
	defer done2()
	if ctx.Err() != nil {
		t.Fatal("a cancel of a command that had answered ended the next one")
	}
}

// A cancel remembered for a command that has not started is let go after a while: a command that
// starts long after it is not ended by it.
func TestAnEarlyCancelExpires(t *testing.T) {
	now := time.Now()
	c := &conn{s: newTestServer(t), now: func() time.Time { return now }}
	c.cancelSession("s1")
	now = now.Add(time.Minute)
	ctx, done := c.running("s1", context.Background())
	defer done()
	if ctx.Err() != nil {
		t.Fatal("a cancel a minute old ended a command starting now")
	}
}
