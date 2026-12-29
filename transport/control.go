// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"fmt"
	"slices"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// control is the daemon's control plane: daemon.jobs, attach, cancel and leave.
func (c *conn) control(ctx context.Context, session acp.SessionId, req protocol.CommandRequest) {
	s := c.s
	reply := func(payload any) { c.emit(ctx, session, resultEvent(newID(), commands.Result{Payload: payload})) }
	fail := func(code, format string, args ...any) {
		c.emit(ctx, session, errorEvent(newID(), code, fmt.Sprintf(format, args...)))
	}
	id := req.Params["id"]
	switch req.Command {
	case protocol.ControlJobs:
		jobs := s.jobs.list()
		if jobs == nil {
			jobs = []Snapshot{}
		}
		reply(map[string]any{"jobs": jobs})
	case protocol.ControlAttach:
		j := s.jobs.get(id)
		if j == nil {
			fail(protocol.CodeUnknownJob, "no job %q", id)
			return
		}
		if snap := j.snapshot(); j.interactive && snap.State == StateRunning {
			fail(protocol.CodeNotAttachable, "job %q belongs to the client that started it", id)
			return
		}
		c.attach(ctx, session, j)
	case protocol.ControlCancel:
		j := s.jobs.get(id)
		if j == nil {
			fail(protocol.CodeUnknownJob, "no job %q", id)
			return
		}
		s.cancelJob(j)
		select {
		case <-j.done:
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
		reply(j.snapshot())
	case protocol.ControlLeave:
		ids := []string{}
		for _, j := range s.jobs.ownedBy(c) {
			s.cancelJob(j)
			ids = append(ids, j.id)
		}
		slices.Sort(ids)
		reply(map[string]any{"cancelled": ids})
	case protocol.ControlStop:
		c.stopControl(ctx, session, req)
	default:
		fail(protocol.CodeUnknownCommand, "no control is named %q", req.Command)
	}
}

// attach streams a job to this session: its events so far, then live until it ends. A question
// the job waits on is recapped (a presence ask to the owner's apps alone) and put to this client
// too, when it may answer it.
func (c *conn) attach(ctx context.Context, session acp.SessionId, j *job) {
	w, pending := j.watch(ctx, c, session)
	defer j.unwatch(w)
	// A presence ask carries what is to be signed: the owner's apps alone see it at all.
	if pending != nil && !j.finished() && (pending.ask.Kind != protocol.KindPresence || c.ownersApp()) {
		q := pending.ask
		c.emit(ctx, session, protocol.Event{Type: protocol.TypeAsk, JobID: j.id, AskID: q.ID, Question: q.Text,
			Options: q.Options, Payload: q.Report, AskKind: q.Kind})
		if c.mayAnswer(j, q) {
			go func() {
				qctx, cancel := context.WithCancel(ctx)
				defer cancel()
				go func() {
					select {
					case <-j.done:
						cancel()
					case <-qctx.Done():
					}
				}()
				if a, err := c.ask(qctx, session, q); err == nil {
					pending.offer(a)
				}
			}()
		}
	}
	select {
	case <-j.done:
	case <-ctx.Done():
	}
}

// mayAnswer is whether this client may answer a question of job j: anyone an ordinary one, only
// the owner's (ownersApp: the owner's own connection or a verified Outwright app) a confirm and a
// presence ask, and a setup question whoever it is put to (ownerReaches).
func (c *conn) mayAnswer(j *job, q protocol.Ask) bool {
	switch q.Kind {
	case protocol.KindConfirm, protocol.KindPresence:
		return c.ownersApp()
	case protocol.KindSetup:
		return j.ownerReaches(c)
	}
	return true
}
