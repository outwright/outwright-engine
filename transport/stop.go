// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// stopControl is daemon.stop: refused while a job runs or waits on the owner (the payload names
// them), unless force (stop now) or when_done (stop once the last one ends, refusing new commands
// meanwhile).
func (c *conn) stopControl(ctx context.Context, session acp.SessionId, req protocol.CommandRequest) {
	s := c.s
	force, whenDone := req.Params["force"] == "true", req.Params["when_done"] == "true"
	switch {
	case force && whenDone:
		c.emit(ctx, session, errorEvent(newID(), protocol.CodeInvalidInput, "daemon.stop takes force or when_done, not both"))
	case force:
		c.emit(ctx, session, resultEvent(newID(), commands.Result{Payload: map[string]bool{"stopping": true}}))
		s.Stop()
	case whenDone:
		s.holdMu.Lock()
		s.stopping.Store(true)
		s.holdMu.Unlock()
		c.emit(ctx, session, resultEvent(newID(), commands.Result{Payload: map[string]bool{"stopping": true}}))
		s.stopIfDone()
	default:
		// Decided under the admissions' lock: a command admitted is in flight, and one admitted
		// after this is refused.
		s.holdMu.Lock()
		busy := s.busy()
		if len(busy) == 0 {
			s.stopping.Store(true)
		}
		s.holdMu.Unlock()
		if len(busy) > 0 {
			snaps := make([]Snapshot, 0, len(busy))
			for _, j := range busy {
				snaps = append(snaps, j.snapshot())
			}
			ev := errorEvent(newID(), protocol.CodeJobsRunning, "jobs are running; stop with force, or when_done to stop once they end")
			ev.Payload, _ = json.Marshal(map[string]any{"jobs": snaps})
			c.emit(ctx, session, ev)
			return
		}
		c.emit(ctx, session, resultEvent(newID(), commands.Result{Payload: map[string]bool{"stopping": true}}))
		// A command in flight (a read, one becoming a job) ends first.
		s.stopIfDone()
	}
}

// stopGrace is how long a stopping daemon gives its clients to go before it closes their
// connections: long enough for the last answers to reach them.
const stopGrace = 500 * time.Millisecond

// awaitConns waits until every connection has gone, or for d (until graceOver, when a test set it).
func (s *Server) awaitConns(ctx context.Context, d time.Duration) {
	deadline := time.Now().Add(d)
	over := func() bool {
		if s.graceOver == nil {
			return !time.Now().Before(deadline)
		}
		select {
		case <-s.graceOver:
			return true
		default:
			return false
		}
	}
	for !over() && ctx.Err() == nil {
		s.mu.Lock()
		n := len(s.conns)
		s.mu.Unlock()
		if n == 0 {
			return
		}
		s.rest(ctx)
	}
}

// rest is the pause between two looks at what a stop or a wait waits for: s.pause, or 10 ms, or
// less when ctx ends.
func (s *Server) rest(ctx context.Context) {
	if s.pause != nil {
		s.pause()
		return
	}
	t := time.NewTimer(10 * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// Stop has the daemon stop listening: Listen returns once its connections have gone.
func (s *Server) Stop() { s.stopOnce.Do(func() { close(s.stop) }) }

// StopWhenDone stops the daemon once the commands under way have answered, taking no new one; a
// question waiting on the owner is cancelled.
func (s *Server) StopWhenDone() {
	s.holdMu.Lock()
	s.stopping.Store(true)
	s.holdMu.Unlock()
	for _, j := range s.jobsIn(StateWaiting) {
		s.cancelJob(j)
	}
	s.stopIfDone()
}

// Stopped is closed once the daemon was told to stop (Stop).
func (s *Server) Stopped() <-chan struct{} { return s.stop }

// Drain waits until each client of a stopped server has gone, or ctx ends: the time the caller
// gives the last answers to reach them.
func (s *Server) Drain(ctx context.Context) {
	for ctx.Err() == nil {
		s.mu.Lock()
		n := len(s.conns)
		s.mu.Unlock()
		if n == 0 {
			return
		}
		s.rest(ctx)
	}
}

// stopped is whether the daemon was told to stop (Stop).
func (s *Server) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// busy is every job running or waiting on the owner.
func (s *Server) busy() []*job { return append(s.jobsIn(StateRunning), s.jobsIn(StateWaiting)...) }

// stopIfDone stops a daemon told to stop when done, once no job runs or waits.
func (s *Server) stopIfDone() {
	if s.stopping.Load() && len(s.busy()) == 0 && s.inFlight() == 0 {
		s.Stop()
	}
}
