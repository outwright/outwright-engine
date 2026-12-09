// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"slices"
	"strings"
)

// Sent is how many bytes the server has written to its connections so far, all of them together:
// a test's clock of a network's time (bytes over a rate) reads it.
func (s *Server) Sent() int64 { return s.sent.Load() }

// DropFetchAfter makes the next FETCH of whole bodies send bodies of them and then cut its
// connection, unanswered (a network dropping mid-batch).
func (s *Server) DropFetchAfter(bodies int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchDropAfter = max(bodies, 0)
}

// HoldFetchAfter makes the next FETCH of whole bodies send that many bodies (at least one) and
// hold the rest of its answer, counted in Held, until ReleaseFetchAfter, a Stop, or the client
// letting the connection go (a large set the client stops reading part way).
func (s *Server) HoldFetchAfter(bodies int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchHoldAfter = max(bodies, 1)
	s.fetchRest = make(chan struct{})
}

// ReleaseFetchAfter sends the rest of the answer HoldFetchAfter holds.
func (s *Server) ReleaseFetchAfter() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchRest != nil {
		close(s.fetchRest)
		s.fetchRest = nil
	}
}

// countHeld adds delta to the commands held now (Held).
func (s *Server) countHeld(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldNow += delta
}

// RefuseBodyFetches answers every FETCH of whole bodies with answer (as "NO [UNAVAILABLE] Try
// later"); "" answers them again.
func (s *Server) RefuseBodyFetches(answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodyRefusal = answer
}

// RefuseBodyOf answers every FETCH of whole bodies that names the message uid of the folder at
// path with answer (as "NO [SERVERBUG] Cannot read it"): one message the server cannot give.
func (s *Server) RefuseBodyOf(path string, uid uint32, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bodyRefusedOf == nil {
		s.bodyRefusedOf = map[string]map[uint32]string{}
	}
	if s.bodyRefusedOf[path] == nil {
		s.bodyRefusedOf[path] = map[uint32]string{}
	}
	s.bodyRefusedOf[path][uid] = answer
}

// HoldAppends keeps every APPEND unanswered until ReleaseAppends (a large upload in flight).
func (s *Server) HoldAppends() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendsHeld = true
}

// ReleaseAppends answers the held APPENDs, and later ones at once.
func (s *Server) ReleaseAppends() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendsHeld = false
}

// HoldBodies keeps every FETCH of whole bodies (BODY.PEEK[], whole or by range) unanswered until
// ReleaseBodies (a large message on its way); a FETCH of parts by their section is answered.
func (s *Server) HoldBodies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodiesHeld = true
}

// ReleaseBodies answers the held FETCHes of whole bodies, and later ones at once.
func (s *Server) ReleaseBodies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bodiesHeld = false
}

// PeakSearching is the most SEARCHes served at once, on any connections.
func (s *Server) PeakSearching() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peakSearching
}

// startSearch counts command when it is a SEARCH; held by s.mu.
func (s *Server) startSearch(command []byte) bool {
	if !strings.Contains(strings.ToUpper(string(command)), " SEARCH ") {
		return false
	}
	s.searching++
	s.peakSearching = max(s.peakSearching, s.searching)
	return true
}

// wholeBodies is whether a FETCH's items ask for whole bodies.
func wholeBodies(items []string) bool {
	return slices.Contains(items, "BODY.PEEK[]") || slices.Contains(items, "BODY[]")
}
