// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"errors"
	"sync"
)

// errStopping is a command refused because the daemon stops once its jobs are done.
var errStopping = errors.New("transport: the daemon is stopping")

// flight is one command admitted to run, from its admission until it is a job in the table (which
// then tracks it) or, for a read or a settings request, until it is answered. A held or stopping
// server counts, waits for and cancels its flights as it does running jobs, so nothing slips
// between a check and the job table.
type flight struct {
	s      *Server
	cancel context.CancelFunc
	once   sync.Once
}

// admit waits while the server is held and admits a command, refusing it once the daemon is
// stopping (errStopping); its context is ctx's, cancelled by CancelRunning.
func (s *Server) admit(ctx context.Context) (*flight, context.Context, error) {
	for {
		s.holdMu.Lock()
		if held := s.held; held != nil {
			s.releaseWaiters++
			s.holdMu.Unlock()
			select {
			case <-held:
				s.leaveReleaseWait()
				continue
			case <-ctx.Done():
				s.leaveReleaseWait()
				return nil, nil, ctx.Err()
			}
		}
		if s.stopping.Load() {
			s.holdMu.Unlock()
			return nil, nil, errStopping
		}
		fctx, cancel := context.WithCancel(ctx)
		f := &flight{s: s, cancel: cancel}
		if s.flights == nil {
			s.flights = map[*flight]struct{}{}
		}
		s.flights[f] = struct{}{}
		s.holdMu.Unlock()
		return f, fctx, nil
	}
}

// leave ends the flight: its command answered, or now a job in the table. Leaving twice is leaving.
func (f *flight) leave() {
	f.once.Do(func() {
		f.s.holdMu.Lock()
		delete(f.s.flights, f)
		f.s.holdMu.Unlock()
		f.s.stopIfDone()
	})
}

func (s *Server) leaveReleaseWait() {
	s.holdMu.Lock()
	s.releaseWaiters--
	s.holdMu.Unlock()
}

// WaitingRelease is how many commands, and jobs going on, wait for a held server's release.
func (s *Server) WaitingRelease() int {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	return s.releaseWaiters
}

// inFlight is how many commands are admitted and not yet answered or jobs.
func (s *Server) inFlight() int {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	return len(s.flights)
}

// cancelFlights cancels every command in flight.
func (s *Server) cancelFlights() {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	for f := range s.flights {
		f.cancel()
	}
}
