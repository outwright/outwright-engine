// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// scripted is a daemon answering from a script over an in-process pipe: what it was sent is kept,
// and each prompt is answered by script.
type scripted struct {
	acp.Agent // the methods the client never calls
	conn      *acp.AgentSideConnection
	version   string
	plan      string

	mu       sync.Mutex
	init     acp.InitializeRequest
	prompts  []acp.PromptRequest
	sessions int
	// script answers one prompt: it may send events and ask, then answers the prompt's response
	// or an error.
	script func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error)
}

func (d *scripted) Initialize(_ context.Context, r acp.InitializeRequest) (acp.InitializeResponse, error) {
	d.mu.Lock()
	d.init = r
	d.mu.Unlock()
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		AgentInfo:       &acp.Implementation{Name: protocol.DaemonName, Version: d.version},
		Meta:            map[string]any{protocol.MetaPlan: d.plan},
	}, nil
}

func (d *scripted) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions++
	return acp.NewSessionResponse{SessionId: acp.SessionId(fmt.Sprintf("s%d", d.sessions))}, nil
}

func (d *scripted) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	d.mu.Lock()
	d.prompts = append(d.prompts, p)
	d.mu.Unlock()
	return d.script(ctx, d, p)
}

func (d *scripted) Cancel(context.Context, acp.CancelNotification) error { return nil }

// request is the command the prompt carries.
func request(t *testing.T, p acp.PromptRequest) protocol.CommandRequest {
	t.Helper()
	var r protocol.CommandRequest
	if len(p.Prompt) != 1 || p.Prompt[0].Text == nil || json.Unmarshal([]byte(p.Prompt[0].Text.Text), &r) != nil {
		t.Errorf("prompt %+v", p.Prompt)
	}
	return r
}

// send sends one event text on the prompt's session.
func (d *scripted) send(ctx context.Context, session acp.SessionId, text string) {
	_ = d.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: session, Update: acp.UpdateAgentMessageText(text)})
}

func event(t *testing.T, e protocol.Event) string {
	t.Helper()
	e.Protocol = protocol.ProtocolVersion
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// over connects a client to a scripted daemon.
func over(t *testing.T, d *scripted, opts ...Option) *Client {
	t.Helper()
	a, b := net.Pipe()
	d.conn = acp.NewAgentSideConnection(d, a, a)
	c, err := Over(ctx(t), b, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = a.Close() })
	return c
}

func end(ctx context.Context) (acp.PromptResponse, error) {
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, ctx.Err()
}

// The handshake gives the client's name and asks for broadcasts as told; the daemon's version
// and plan are read from its answer.
func TestTheHandshakeSaysWhoAndReadsTheDaemon(t *testing.T) {
	d := &scripted{version: "1.2.3", plan: "plus"}
	c := over(t, d, WithClientName(protocol.ClientMCP), WithVersion("1.2.0"), WithBroadcasts())
	if c.DaemonVersion() != "1.2.3" || c.Plan() != "plus" {
		t.Errorf("daemon %q plan %q", c.DaemonVersion(), c.Plan())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.init.ClientInfo == nil || d.init.ClientInfo.Name != protocol.ClientMCP || d.init.ClientInfo.Version != "1.2.0" {
		t.Errorf("client info %+v", d.init.ClientInfo)
	}
	if d.init.Meta[protocol.MetaBroadcasts] != true {
		t.Errorf("broadcasts not asked for: %v", d.init.Meta)
	}
	plain := &scripted{}
	over(t, plain)
	plain.mu.Lock()
	defer plain.mu.Unlock()
	if plain.init.ClientInfo != nil || plain.init.Meta[protocol.MetaBroadcasts] != nil {
		t.Errorf("a plain client named itself or asked for broadcasts: %+v", plain.init)
	}
}

// A command's events reach on in order and its result is answered; a broadcast goes to
// OnBroadcast, not the command; an event this build does not know is ignored.
func TestRunSeesItsEventsAndBroadcastsGoApart(t *testing.T) {
	d := &scripted{}
	d.script = func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeProgress, JobID: "j1", Note: "a"}))
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeMail, Payload: json.RawMessage(`{}`)}))
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: "from-the-future", JobID: "j1"}))
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(`{"n":1}`)}))
		return end(ctx)
	}
	c := over(t, d)
	var mu sync.Mutex
	var casts []string
	c.OnBroadcast(func(e protocol.Event) { mu.Lock(); casts = append(casts, e.Type); mu.Unlock() })
	var seen []string
	res, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, func(e protocol.Event) { seen = append(seen, e.Type) })
	if err != nil || res.Type != protocol.TypeResult || string(res.Payload) != `{"n":1}` {
		t.Fatalf("result %+v %v", res, err)
	}
	if len(seen) != 2 || seen[0] != protocol.TypeProgress || seen[1] != protocol.TypeResult {
		t.Errorf("seen %v", seen)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(casts) != 1 || casts[0] != protocol.TypeMail {
		t.Errorf("broadcasts %v", casts)
	}
}

// A command that ends without a result or error is an error; an event that does not decode
// makes the daemon one this client cannot use.
func TestRunWithoutAResultOrWithAnUnreadableEventFails(t *testing.T) {
	d := &scripted{script: func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeProgress, JobID: "j1"}))
		return end(ctx)
	}}
	c := over(t, d)
	if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); err == nil || errors.Is(err, ErrMismatch) {
		t.Errorf("no result: %v", err)
	}
	bad := &scripted{script: func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		d.send(ctx, p.SessionId, `{"protocol":99,"type":"result","job_id":"j"}`)
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}}
	cb := over(t, bad)
	if _, err := cb.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); !errors.Is(err, ErrMismatch) {
		t.Errorf("an unreadable event: %v", err)
	}
	failing := &scripted{script: func(context.Context, *scripted, acp.PromptRequest) (acp.PromptResponse, error) {
		return acp.PromptResponse{}, acp.NewInternalError(nil)
	}}
	if _, err := over(t, failing).Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); err == nil {
		t.Error("a refused prompt answered")
	}
}

// RunChosen carries the owner's choice on the prompt; Run does not. A client that answers
// questions says the owner is there.
func TestRunChosenCarriesTheChoice(t *testing.T) {
	d := &scripted{}
	d.script = func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}
	c := over(t, d, WithAsk(func(context.Context, protocol.Ask) (protocol.Answer, error) { return protocol.Answer{}, nil }))
	if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "send"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RunChosen(ctx(t), protocol.CommandRequest{Command: "send"}, nil); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.prompts[0].Meta[protocol.MetaChosen] != nil || d.prompts[1].Meta[protocol.MetaChosen] != true {
		t.Errorf("meta %v / %v", d.prompts[0].Meta, d.prompts[1].Meta)
	}
	if !request(t, d.prompts[0]).ExpectOwner {
		t.Error("a client that answers did not say the owner is there")
	}
}

// An ordinary question is answered through WithAsk; a confirm (the gate asking the owner), a
// question to a client without WithAsk, and one the AskFunc fails, are refused.
func TestQuestionsAreAnsweredOrRefused(t *testing.T) {
	type outcome struct {
		selected bool
		answer   any
	}
	ask := func(d *scripted, ctx context.Context, s acp.SessionId, q protocol.Ask) outcome {
		resp, err := d.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
			SessionId: s, ToolCall: acp.ToolCallUpdate{ToolCallId: acp.ToolCallId(q.ID)},
			Options: []acp.PermissionOption{{OptionId: protocol.AskOptionID, Name: protocol.AskOptionID, Kind: acp.PermissionOptionKindAllowOnce}},
			Meta:    map[string]any{protocol.MetaAsk: q},
		})
		if err != nil {
			t.Errorf("ask: %v", err)
		}
		return outcome{resp.Outcome.Selected != nil, resp.Meta[protocol.MetaAnswer]}
	}
	var got []outcome
	d := &scripted{}
	d.script = func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		got = append(got,
			ask(d, ctx, p.SessionId, protocol.Ask{ID: "q1", Text: "Which?"}),
			ask(d, ctx, p.SessionId, protocol.Ask{ID: "q2", Kind: protocol.KindConfirm, Text: "Send?"}),
			ask(d, ctx, p.SessionId, protocol.Ask{ID: "fail", Text: "Fail?"}))
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}
	var asked []string
	c := over(t, d, WithAsk(func(_ context.Context, q protocol.Ask) (protocol.Answer, error) {
		asked = append(asked, q.ID)
		if q.ID == "fail" {
			return protocol.Answer{}, errors.New("no")
		}
		return protocol.Answer{Text: "this one"}, nil
	}))
	if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !got[0].selected || got[1].selected || got[2].selected {
		t.Fatalf("outcomes %+v", got)
	}
	if a, _ := got[0].answer.(map[string]any); a["text"] != "this one" {
		t.Errorf("answer %v", got[0].answer)
	}
	if len(asked) != 2 || asked[0] != "q1" || asked[1] != "fail" {
		t.Errorf("the AskFunc was asked %v", asked)
	}
	got = nil
	plain := &scripted{script: d.script}
	if _, err := over(t, plain).Run(ctx(t), protocol.CommandRequest{Command: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	for i, o := range got {
		if o.selected {
			t.Errorf("%d: answered without WithAsk", i)
		}
	}
}

// The daemon asking for files or terminals is refused: this client gives neither.
func TestTheClientGivesNoFilesOrTerminals(t *testing.T) {
	var errs []error
	d := &scripted{}
	d.script = func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		s := p.SessionId
		_, e1 := d.conn.ReadTextFile(ctx, acp.ReadTextFileRequest{SessionId: s, Path: "/etc/hosts"})
		_, e2 := d.conn.WriteTextFile(ctx, acp.WriteTextFileRequest{SessionId: s, Path: "/tmp/x", Content: "x"})
		_, e3 := d.conn.CreateTerminal(ctx, acp.CreateTerminalRequest{SessionId: s, Command: "sh"})
		_, e4 := d.conn.KillTerminal(ctx, acp.KillTerminalRequest{SessionId: s, TerminalId: "t"})
		_, e5 := d.conn.TerminalOutput(ctx, acp.TerminalOutputRequest{SessionId: s, TerminalId: "t"})
		_, e6 := d.conn.ReleaseTerminal(ctx, acp.ReleaseTerminalRequest{SessionId: s, TerminalId: "t"})
		_, e7 := d.conn.WaitForTerminalExit(ctx, acp.WaitForTerminalExitRequest{SessionId: s, TerminalId: "t"})
		errs = []error{e1, e2, e3, e4, e5, e6, e7}
		d.send(ctx, s, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}
	if _, err := over(t, d).Run(ctx(t), protocol.CommandRequest{Command: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	for i, err := range errs {
		var re *acp.RequestError
		if !errors.As(err, &re) || re.Code != -32601 {
			t.Errorf("%d: %v, want method not found", i, err)
		}
	}
}

// Attach and StopDaemon send their job control with its params; a stop refused for running
// jobs is a JobsRunningError naming them, any other refusal an EventError with its code.
func TestStopAndAttachSendTheirControl(t *testing.T) {
	var reply protocol.Event
	d := &scripted{}
	d.script = func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		r := reply
		r.JobID = "j"
		d.send(ctx, p.SessionId, event(t, r))
		return end(ctx)
	}
	c := over(t, d)
	reply = protocol.Event{Type: protocol.TypeResult}
	if _, err := c.Attach(ctx(t), "job-7", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.StopDaemon(ctx(t), true, true); err != nil {
		t.Fatal(err)
	}
	reply = protocol.Event{Type: protocol.TypeError, Code: protocol.CodeJobsRunning, Payload: json.RawMessage(`{"jobs":[{"id":"a"},{"id":"b"}]}`)}
	err := c.StopDaemon(ctx(t), false, false)
	var jr *JobsRunningError
	if !errors.As(err, &jr) || !errors.Is(err, ErrJobsRunning) || len(jr.Jobs) != 2 || jr.Error() == "" {
		t.Errorf("jobs running: %v", err)
	}
	reply = protocol.Event{Type: protocol.TypeError, Code: protocol.CodeUnknownCommand}
	var ee *EventError
	if err := c.StopDaemon(ctx(t), false, false); !errors.As(err, &ee) || ee.Code != protocol.CodeUnknownCommand || ee.Error() == "" {
		t.Errorf("unknown: %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	attach, stop, plain := request(t, d.prompts[0]), request(t, d.prompts[1]), request(t, d.prompts[2])
	if attach.Command != protocol.ControlAttach || attach.Params["id"] != "job-7" {
		t.Errorf("attach %+v", attach)
	}
	if stop.Command != protocol.ControlStop || stop.Params["force"] != "true" || stop.Params["when_done"] != "true" {
		t.Errorf("stop %+v", stop)
	}
	if len(plain.Params) != 0 {
		t.Errorf("a plain stop sent %v", plain.Params)
	}
}

// A settings answer that does not read is a daemon this client cannot use.
func TestAnUnreadableSettingsAnswerIsAMismatch(t *testing.T) {
	d := &scripted{script: func(ctx context.Context, _ *scripted, _ acp.PromptRequest) (acp.PromptResponse, error) {
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn, Meta: map[string]any{protocol.MetaSettings: "not an object"}}, nil
	}}
	if _, err := over(t, d).Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet}); !errors.Is(err, ErrMismatch) {
		t.Errorf("%v", err)
	}
	refused := &scripted{script: func(context.Context, *scripted, acp.PromptRequest) (acp.PromptResponse, error) {
		return acp.PromptResponse{}, &acp.RequestError{Code: -32000, Message: "no", Data: map[string]any{"code": "declined"}}
	}}
	var ce *ControlError
	if _, err := over(t, refused).Settings(ctx(t), protocol.SettingsRequest{Operation: protocol.SettingsGet}); !errors.As(err, &ce) || ce.Code != "declined" || ce.Error() == "" {
		t.Errorf("%v", err)
	}
}

// Done closes when the daemon's end of the connection goes, as when the daemon restarts, so a
// client that outlives it can tell and dial again.
func TestDoneClosesWhenTheDaemonGoes(t *testing.T) {
	a, b := net.Pipe()
	d := &scripted{}
	d.conn = acp.NewAgentSideConnection(d, a, a)
	c, err := Over(ctx(t), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	select {
	case <-c.Done():
		t.Fatal("done while the daemon is there")
	default:
	}
	_ = a.Close()
	wait.Recv(t, "done after the daemon went", c.Done())
}

// An event that does not decode fails only the command it came on: the next command on the same
// connection is answered.
func TestUndecodableEventFailsOnlyItsRun(t *testing.T) {
	first := true
	d := &scripted{script: func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		if first {
			first = false
			d.send(ctx, p.SessionId, `{"protocol":99,"type":"result","job_id":"j"}`)
		}
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}}
	c := over(t, d)
	if _, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); !errors.Is(err, ErrMismatch) {
		t.Errorf("the run with an unreadable event: %v", err)
	}
	if res, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, nil); err != nil || res.Type != protocol.TypeResult {
		t.Errorf("the next run: %+v %v", res, err)
	}
}

// A long job's stream (an attach to a job of many events) keeps no more than its end: every event
// reaches on, and what the client holds stays one event however many came.
func TestStreamKeepsOnlyTheEnd(t *testing.T) {
	const events = 10_000
	// The daemon runs at most this far ahead of what the client has taken, as the daemon's own
	// bursts do (a replay keeps 256): the ACP connection closes once over 1024 notifications wait
	// (#244), which a busy machine reached with all 10,000 sent at once.
	const ahead = 500
	// credit holds one token per event the daemon may still send ahead: it takes one before each
	// send, and the client gives one back for each event it took.
	credit := make(chan struct{}, ahead)
	for range ahead {
		credit <- struct{}{}
	}
	d := &scripted{script: func(ctx context.Context, d *scripted, p acp.PromptRequest) (acp.PromptResponse, error) {
		for i := range events {
			select {
			case <-credit:
			case <-ctx.Done():
				return end(ctx)
			}
			d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeProgress, JobID: "j", Note: fmt.Sprint(i)}))
		}
		d.send(ctx, p.SessionId, event(t, protocol.Event{Type: protocol.TypeResult, JobID: "j"}))
		return end(ctx)
	}}
	c := over(t, d)
	seen, most := 0, 0
	res, err := c.Run(ctx(t), protocol.CommandRequest{Command: "about"}, func(protocol.Event) {
		seen++
		select {
		case credit <- struct{}{}:
		default: // the result, sent on no credit
		}
		c.mu.Lock()
		for _, s := range c.sessions {
			most = max(most, s.kept())
		}
		c.mu.Unlock()
	})
	if err != nil || res.Type != protocol.TypeResult {
		t.Fatalf("result %+v %v", res, err)
	}
	if seen != events+1 {
		t.Errorf("on saw %d events, want %d", seen, events+1)
	}
	if most > 1 {
		t.Errorf("the stream held %d events at once, want at most 1", most)
	}
}

// kept is how many events s holds: its end once it came, else none.
func (s *stream) kept() int {
	if s.ended {
		return 1
	}
	return 0
}
