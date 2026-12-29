// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"encoding/json"
	"slices"

	"github.com/outwright/outwright-engine/protocol"
)

// Broadcaster is how a service tells every listening client something that belongs to no job.
// The composition gives the server to the services that need it.
type Broadcaster interface {
	Broadcast(e protocol.Event)
	// BroadcastSticky broadcasts e and keeps it as key's last event, sent to every client that
	// subscribes later (an account's sync state).
	BroadcastSticky(key string, e protocol.Event)
	// DropSticky forgets key's last event (the account is gone).
	DropSticky(key string)
	// BroadcastToApps broadcasts e to the listening connections that are an Outwright app (the
	// owner's own in-process connection, or a peer the system verified as one of its apps; never
	// the command line or the MCP server), and answers whether any received it.
	BroadcastToApps(e protocol.Event) bool
}

// Broadcast sends an event to every connection that opted in at the handshake. A broadcast
// carries no job id; the receiver ignores the session it is addressed on.
func (s *Server) Broadcast(e protocol.Event) {
	e.JobID = ""
	for _, c := range s.listeners() {
		if c.wants(e.Type) {
			c.emit(c.life, c.broadcastSession, e)
		}
	}
}

// BroadcastToApps is Broadcast to the connections that are an Outwright app alone, and says
// whether there was one.
func (s *Server) BroadcastToApps(e protocol.Event) bool {
	e.JobID = ""
	received := false
	for _, c := range s.listeners() {
		if c.ownersApp() && c.wants(e.Type) {
			c.emit(c.life, c.broadcastSession, e)
			received = true
		}
	}
	return received
}

// wanted is whether any listening client wants broadcasts of type t, so one nobody wants is not
// even made.
func (s *Server) wanted(t string) bool {
	return slices.ContainsFunc(s.listeners(), func(c *conn) bool { return c.wants(t) })
}

// BroadcastSticky is Broadcast, with e kept as key's last event for clients that subscribe later.
func (s *Server) BroadcastSticky(key string, e protocol.Event) {
	e.JobID = ""
	s.stickyMu.Lock()
	defer s.stickyMu.Unlock()
	s.sticky[key] = e
	s.Broadcast(e)
}

// DropSticky forgets key's last event.
func (s *Server) DropSticky(key string) {
	s.stickyMu.Lock()
	defer s.stickyMu.Unlock()
	delete(s.sticky, key)
}

func (s *Server) listeners() []*conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*conn
	for c := range s.conns {
		if c.listening.Load() {
			out = append(out, c)
		}
	}
	return out
}

const (
	jobStarted = "started"
	jobEnded   = "ended"
	jobWaiting = "waiting"
	jobResumed = "resumed"
)

// jobPayload is the job broadcast: which job, and what happened. Never its params or result.
type jobPayload struct {
	Job     string `json:"job"`
	Command string `json:"command"`
	Event   string `json:"event"`
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (s *Server) broadcastJob(j *job, event, outcome, reason string) {
	if !s.wanted(protocol.TypeJob) {
		return
	}
	b, err := json.Marshal(jobPayload{Job: j.id, Command: j.command, Event: event, Outcome: outcome, Reason: reason})
	if err != nil {
		return
	}
	s.Broadcast(protocol.Event{Type: protocol.TypeJob, Payload: b})
}
