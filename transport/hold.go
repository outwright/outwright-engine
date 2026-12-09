// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"time"
)

// Hold makes every command and settings request from now on wait for Release (an engine being
// suspended runs none, its store closed); broadcasts and subscriptions go on, and so does the
// control plane (jobs, attach, cancel). Holding twice is holding.
func (s *Server) Hold() {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if s.held == nil {
		s.held = make(chan struct{})
	}
}

// Release lets the commands Hold kept waiting go on.
func (s *Server) Release() {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	if s.held != nil {
		close(s.held)
		s.held = nil
	}
}

// waitReleased waits while the server is held, until ctx ends.
func (s *Server) waitReleased(ctx context.Context) error {
	for {
		s.holdMu.Lock()
		held := s.held
		if held == nil {
			s.holdMu.Unlock()
			return nil
		}
		s.releaseWaiters++
		s.holdMu.Unlock()
		select {
		case <-held:
			s.leaveReleaseWait()
		case <-ctx.Done():
			s.leaveReleaseWait()
			return ctx.Err()
		}
	}
}

// WaitRunning returns once no job is running (one waiting on the owner isn't), or with ctx's
// error when it ends first.
func (s *Server) WaitRunning(ctx context.Context) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for s.running() > 0 || s.inFlight() > 0 {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// CancelRunning cancels every running job, never one waiting on the owner.
func (s *Server) CancelRunning() {
	s.cancelFlights()
	for _, j := range s.jobsIn(StateRunning) {
		s.cancelJob(j)
	}
}

func (s *Server) running() int { return len(s.jobsIn(StateRunning)) }

// jobsIn is every job in state.
func (s *Server) jobsIn(state JobState) []*job {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	var out []*job
	for _, j := range s.jobs.jobs {
		j.mu.Lock()
		in := j.state == state
		j.mu.Unlock()
		if in {
			out = append(out, j)
		}
	}
	return out
}
