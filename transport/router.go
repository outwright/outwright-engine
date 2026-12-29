// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

var endTurn = acp.PromptResponse{StopReason: acp.StopReasonEndTurn}

// receivedKey carries when the router took a prompt, for the command's log line (execute).
type receivedKey struct{}

// Prompt routes one prompt: a control envelope, the control plane, the catalog, or a command.
func (c *conn) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	ctx = context.WithValue(ctx, receivedKey{}, time.Now())
	<-c.ready
	// A cancel of the session ends whatever runs on it.
	ctx, done := c.running(p.SessionId, ctx)
	defer done()
	if ctl, isControl, err := protocol.DecodeControlRequest(p.Prompt); isControl {
		if err != nil {
			return acp.PromptResponse{}, acp.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		f, fctx, err := c.s.admit(ctx)
		if err != nil {
			return endTurn, nil
		}
		defer f.leave()
		_, stop := c.keepAlive(ctx, p.SessionId)
		defer stop()
		return c.settings(fctx, ctl)
	}
	req, err := protocol.DecodeCommandRequest(p.Prompt)
	if err != nil {
		c.emit(ctx, p.SessionId, errorEvent(newID(), protocol.CodeInvalidInput, err.Error()))
		return endTurn, nil
	}
	// The control plane goes on whatever the server is doing.
	if strings.HasPrefix(req.Command, protocol.ControlPrefix) {
		ctx, stop := c.keepAlive(ctx, p.SessionId)
		defer stop()
		c.control(ctx, p.SessionId, req)
		return endTurn, nil
	}
	// A held server (suspended) runs no command until it is released; a stopping one runs none.
	f, fctx, err := c.s.admit(ctx)
	switch {
	case errors.Is(err, errStopping):
		c.emit(ctx, p.SessionId, errorEvent(newID(), protocol.CodeStopping, "the daemon is stopping once its jobs are done"))
		return endTurn, nil
	case err != nil:
		return endTurn, nil
	}
	defer f.leave()
	// The client hears the command is at work however long it takes, until it answers; a held
	// engine is at work on none, so a command waiting for its release is not heard as alive.
	ctx, stop := c.keepAlive(ctx, p.SessionId)
	defer stop()
	if req.Command == protocol.CommandCatalog {
		c.emit(ctx, p.SessionId, resultEvent(newID(), commands.Result{Payload: c.s.cfg.Registry.Catalog(c.s.cfg.Plan)}))
		return endTurn, nil
	}
	chosen, _ := p.Meta[protocol.MetaChosen].(bool)
	c.command(ctx, fctx, f, p.SessionId, req, c.ownersApp() && chosen)
	return endTurn, nil
}

// command resolves and runs one catalogued command for this connection: a read under its
// flight's context (fctx), answered on ctx; anything else as a job, which takes over from the
// flight once it is in the table.
func (c *conn) command(ctx, fctx context.Context, f *flight, session acp.SessionId, req protocol.CommandRequest, chosen bool) {
	spec, params, err := c.s.cfg.Registry.Resolve(req.Command, req.Params)
	if err != nil {
		c.emit(ctx, session, failureEvent(newID(), req.Command, err))
		return
	}
	// A command for the owner alone runs on the owner's own connection and a verified app's; on
	// any other nothing of it runs, unless the CLI runs it too (its gate or its secret stands).
	if spec.NotForAgents && !spec.CLI && !c.ownersApp() {
		c.emit(ctx, session, errorEvent(newID(), protocol.CodeRefused, req.Command+" is for Outwright's own apps alone"))
		return
	}
	creq := commands.Request{Params: params, Cursor: req.Cursor, Account: params["account"],
		Writer: model.Writer{Agent: c.clientName == protocol.ClientMCP}, Owner: c.ownersApp(), Chosen: chosen, Conn: c.id}
	if !spec.Read {
		c.submit(ctx, session, spec, creq, req.ExpectOwner, f.leave)
		return
	}
	// A read writes nothing and asks nothing: it runs on the asking connection, as no job.
	id := newID()
	sink := &sessionSink{c: c, session: session, jobID: id}
	if c.ownersApp() {
		// The owner's reads have a connection of their own, none the engine's work waits for.
		fctx = model.OwnersRead(fctx)
	}
	ev, _ := c.s.execute(fctx, id, spec, creq, sink)
	c.emit(ctx, session, ev)
}

// execute runs a handler and answers its terminal event, and the values in it for the submitting
// client alone (Result.Private). A panic fails this command alone. A secret param's value is taken
// out of whatever the command answers, says or asks. Its log line carries what the command adds
// to it (Result.Log).
func (s *Server) execute(ctx context.Context, jobID string, spec commands.Spec, req commands.Request, sink commands.Sink) (ev protocol.Event, private protocol.Secrets) {
	started := time.Now()
	var logged []any
	secrets := secretValues(spec, req)
	if len(secrets) > 0 {
		sink = scrubSink{inner: sink, secrets: secrets}
	}
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("command panicked", "job", jobID, "command", spec.Name)
			ev = errorEvent(jobID, protocol.FailedCode(spec.Name), "the command failed unexpectedly")
		}
		ev = scrubEvent(ev, secrets)
		line := []any{"job", jobID, "command", spec.Name, "outcome", outcome(ev), "ms", time.Since(started).Milliseconds()}
		if received, ok := ctx.Value(receivedKey{}).(time.Time); ok {
			// How long it waited from the router taking it to its start: ms alone cannot show it.
			line = append(line, "waited_ms", started.Sub(received).Milliseconds())
		}
		s.log.Info("command", append(line, logged...)...)
	}()
	if s.cfg.Active != nil {
		s.cfg.Active()
	}
	if !spec.Read {
		// Every change is the owner's own work: its writes go before the background's.
		ctx = model.OwnerFirst(ctx)
	}
	res, err := spec.Run(ctx, req, sink)
	logged = res.Log
	if err != nil {
		return failureEvent(jobID, spec.Name, err), nil
	}
	return resultEvent(jobID, res), res.Private
}

func outcome(e protocol.Event) string {
	if e.Type == protocol.TypeError {
		return e.Code
	}
	return "done"
}

func resultEvent(jobID string, r commands.Result) protocol.Event {
	e := protocol.Event{Type: protocol.TypeResult, JobID: jobID, Answer: strings.TrimSpace(r.Answer), Next: r.Next, Trusted: r.Trusted}
	if r.Payload != nil {
		b, err := json.Marshal(r.Payload)
		if err != nil {
			return errorEvent(jobID, protocol.CodeInvalidInput, "the result could not be encoded")
		}
		e.Payload = b
	}
	return e
}

func errorEvent(jobID, code, msg string) protocol.Event {
	return protocol.Event{Type: protocol.TypeError, JobID: jobID, Code: code, Msg: msg}
}

// failureEvent is the error event for err from command: its own code when it carries one,
// else the command's <name>_failed.
func failureEvent(jobID, command string, err error) protocol.Event {
	var f *commands.Failure
	if errors.As(err, &f) {
		e := errorEvent(jobID, f.Code, f.Msg)
		e.Payload, e.Use, e.Param = f.Payload, f.Use, f.Param
		return e
	}
	if errors.Is(err, context.Canceled) {
		return errorEvent(jobID, protocol.FailedCode(command), "cancelled")
	}
	return errorEvent(jobID, protocol.FailedCode(command), err.Error())
}

// sessionSink is a running command's way to its submitting client.
type sessionSink struct {
	c       *conn
	session acp.SessionId
	jobID   string
}

func (k *sessionSink) Progress(note string) {
	k.c.emit(k.c.life, k.session, protocol.Event{Type: protocol.TypeProgress, JobID: k.jobID, Note: note})
}

// Report tells the submitting client what the read found so far (commands.Reporter).
func (k *sessionSink) Report(note string, payload any) {
	e := progressEvent(note, payload)
	e.JobID = k.jobID
	k.c.emit(k.c.life, k.session, e)
}

func (k *sessionSink) Ask(ctx context.Context, q protocol.Ask) (protocol.Answer, error) {
	if q.ID == "" {
		q.ID = newID()
	}
	q.JobID = k.jobID
	return k.c.ask(ctx, k.session, q)
}

// Settings is the daemon's settings registry (commands/settings): the snapshot, and one key
// changed or reset, the owner asked through the gate's confirm where a setting asks.
type Settings interface {
	Snapshot(ctx context.Context) (settings.Snapshot, error)
	Set(ctx context.Context, key string, value json.RawMessage, confirm settings.Confirm) (json.RawMessage, error)
	Reset(ctx context.Context, key string, confirm settings.Confirm) (json.RawMessage, error)
}

// settings is the settings control: the registry's settings, and the gate's standing rules,
// which change only through a confirm.
func (c *conn) settings(ctx context.Context, ctl protocol.ControlRequest) (acp.PromptResponse, error) {
	req := ctl.Settings
	reg := c.s.cfg.Settings
	confirm := func(ctx context.Context, q protocol.Ask) error { return c.s.confirmSetting(ctx, req.Key, q) }
	if c.ownersApp() {
		// The owner changes the owner's own settings, in an app of theirs: nothing to ask.
		confirm = func(context.Context, protocol.Ask) error { return nil }
	}
	var resp protocol.SettingsResponse
	var err error
	switch {
	case req.Operation == protocol.SettingsGet && reg == nil:
		resp.Snapshot = json.RawMessage(`{"fields":[]}`)
	case req.Operation == protocol.SettingsGet:
		var snap settings.Snapshot
		if snap, err = reg.Snapshot(ctx); err == nil {
			resp.Snapshot, err = json.Marshal(snap)
		}
	case strings.HasPrefix(req.Key, "gate.") || reg == nil:
		var rule string
		if rule, err = c.s.setRule(ctx, req.Key, req.Value, req.Operation == protocol.SettingsReset, confirm); err == nil {
			resp.Value, _ = json.Marshal(rule)
		}
	case req.Operation == protocol.SettingsReset:
		resp.Value, err = reg.Reset(ctx, req.Key, confirm)
	default:
		resp.Value, err = reg.Set(ctx, req.Key, req.Value, confirm)
	}
	if err != nil {
		var f *commands.Failure
		if errors.As(err, &f) {
			return acp.PromptResponse{}, &acp.RequestError{Code: -32000, Message: f.Msg, Data: map[string]any{"code": f.Code}}
		}
		return acp.PromptResponse{}, acp.NewInvalidParams(map[string]any{"error": err.Error()})
	}
	if req.Operation != protocol.SettingsGet && !strings.HasPrefix(req.Key, "gate.") {
		c.s.log.Info("setting changed", "key", settingName(req.Key))
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn, Meta: map[string]any{protocol.MetaSettings: resp}}, nil
}

// settingName is a settings key without the account it names, for the log.
func settingName(key string) string {
	name, _, _ := strings.Cut(key, ".")
	return name
}
