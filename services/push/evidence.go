// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// What mail that came without a push may do: mail older than EvidenceGrace with no push for it
// has the account's push checked, at most once an EvidenceEvery.
const (
	EvidenceGrace = 5 * time.Minute
	EvidenceEvery = time.Hour
)

// MailAdded is the engine's word that mail was added to one of the account's folders: when it is
// the Inbox and mail in it came without a push, the account's push is checked and made again where
// it is lost, in the background. It returns at once; one check runs per account at a time, and
// Close ends a running one.
func (s *Service) MailAdded(account model.AccountID, folder model.FolderID, added int) {
	if added <= 0 || s.currentToken() == nil {
		return
	}
	s.mu.Lock()
	if s.checking[account] {
		s.mu.Unlock()
		return
	}
	s.checking[account] = true
	s.mu.Unlock()
	if !s.beside(func() {
		defer s.doneChecking(account)
		s.evidence(s.quit, account, folder)
	}) {
		s.doneChecking(account)
	}
}

func (s *Service) doneChecking(account model.AccountID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.checking, account)
}

// evidence checks the account's push when folder is its Inbox and holds mail a push missed since
// the last check: whether it did (with this launch's token, push on for the account, and no check
// within the last EvidenceEvery). Push found working is checked without the operation, so the
// owner's actions never wait on it; only a remake takes it.
func (s *Service) evidence(ctx context.Context, account model.AccountID, folder model.FolderID) (checked bool) {
	if s.currentToken() == nil {
		return false
	}
	if f, err := s.cfg.Store.Folder(ctx, folder); err != nil || f.Account != account || f.Kind != model.FolderInbox {
		return false
	}
	r, ok, err := s.registrationOf(ctx, account)
	if err != nil || !ok {
		return false
	}
	now := s.cfg.Now()
	last, _, err := s.cfg.Store.PushRetry(ctx, account)
	if err != nil {
		return false
	}
	missed, err := s.cfg.Store.MissedByPush(ctx, account, last.EvidenceAt, now.Add(-EvidenceGrace))
	if err != nil || !missed {
		return false
	}
	if claimed, _, err := s.cfg.Store.ClaimPushEvidence(ctx, account, now, EvidenceEvery); err != nil || !claimed {
		return false
	}
	if !s.looksLost(ctx, r) {
		return true
	}
	if !s.acquire(ctx) {
		return true
	}
	defer s.release()
	s.cfg.Log.Info("push", "evidence", "lost")
	s.repairFromEvidence(ctx, r)
	return true
}

// looksLost is whether the relay or the mail server no longer has the registration's
// subscription, asked without the operation (nothing is changed but the server side's expiry);
// one that could not be asked is not lost.
func (s *Service) looksLost(ctx context.Context, r Registration) bool {
	device, _, ok, err := s.device(ctx)
	if err != nil {
		return false
	}
	if !ok {
		return true
	}
	if lost, _ := s.isLost(ctx, r, &device); lost {
		return true
	}
	gone, _ := s.renewedIsGone(ctx, r, &device)
	return gone
}

// repairFromEvidence checks the account's push and makes it again where it is lost, with the
// operation held. The registration is read again: push the owner switched off while this waited
// stays off.
func (s *Service) repairFromEvidence(ctx context.Context, r Registration) {
	now, ok, err := s.registrationOf(ctx, r.Account.ID)
	if err != nil || !ok {
		return
	}
	device, token := s.checkedDevice(ctx)
	if token == nil {
		return
	}
	s.checkOne(ctx, now, device, token)
}
