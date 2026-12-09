// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// WaitingForTurn is how many wait for an account's turn (a change or a removal) now, for the tests.
func (s *Service) WaitingForTurn() int { return int(s.waitingTurns.Load()) }

// RenewalWaiters is how many callers wait on a renewal now, for the tests.
func (t *Tokens) RenewalWaiters() int { return int(t.waiters.Load()) }

// MostRenewing is the most renewals that ran at once, for the tests.
func (t *Tokens) MostRenewing() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mostRenewing
}

// KeptSession is whether a JMAP session is kept for the account, for the tests.
func (s *Service) KeptSession(id model.AccountID) bool {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	_, ok := s.sessions[id]
	return ok
}

// AfterSoftwareCheckStarts runs then in Software after it has started a check, before it answers.
func (s *Service) AfterSoftwareCheckStarts(then func()) { s.afterCheckStarts = then }

// WaitSoftware waits for the checks of the servers' software under way, for the tests.
func (s *Service) WaitSoftware() { s.behind().Wait() }

// Held is how many JMAP sessions and answers of none the source keeps, for the tests.
func (j *JMAPSource) Held() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.sessions) + len(j.none)
}

// DAVSoftware is what the account's CalDAV or CardDAV server says it runs (its Server header),
// read from one OPTIONS request to the account's address with its credential; empty where the
// side is off, comes over Graph, has no address, or the server says nothing. The text is the
// server's.
func (s *Service) DAVSoftware(ctx context.Context, a model.Account, service DAVService) string {
	software, _ := s.davSoftware(ctx, a, service)
	return software
}
