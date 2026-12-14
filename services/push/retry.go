// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// How long renewal waits before it tries an account again after a passing failure: FirstWait,
// doubling per failure in a row, never more than LongestWait.
const (
	FirstWait   = 15 * time.Minute
	LongestWait = 12 * time.Hour
	// notSetUpLimit is how many times in a row a mail server may take the setup and not prove
	// itself before renewal takes it as not set up for push.
	notSetUpLimit = 3
)

// refusedNotSetUp is the refusal kept for a server that never proved itself.
const refusedNotSetUp = CodeNotSetUp

// due is whether renewal may try to make push for the account now: no lasting refusal kept, and
// its wait after the last passing failure over.
func (s *Service) due(ctx context.Context, account model.AccountID) bool {
	r, ok, err := s.cfg.Store.PushRetry(ctx, account)
	if err != nil {
		return false
	}
	if !ok {
		return true
	}
	return r.Refused == "" && !s.cfg.Now().Before(r.Next)
}

// failed keeps what renewal's try for the account ended with: a lasting refusal, or the third
// server in a row that did not prove itself, is kept as refused (true: push for it is off for
// good); any other failure doubles the wait before the next try.
func (s *Service) failed(ctx context.Context, account model.AccountID, err error) (refused bool) {
	s.noteFailure(account, err)
	r, _, rerr := s.cfg.Store.PushRetry(ctx, account)
	if rerr != nil {
		return isFinalRefusal(err)
	}
	r.Account = account
	if errors.Is(err, ErrNotSetUp) {
		r.NotSetUp++
	} else {
		r.NotSetUp = 0
	}
	switch {
	case isFinalRefusal(err):
		r.Refused = Code(err)
	case r.NotSetUp >= notSetUpLimit:
		r.Refused = refusedNotSetUp
	default:
		r.Failures++
		r.Next = s.cfg.Now().Add(backoff(r.Failures))
	}
	_ = s.cfg.Store.SetPushRetry(ctx, r)
	return r.Refused != ""
}

// noteFailure logs and journals a failure renewal met for the account, by its code (renewCode).
func (s *Service) noteFailure(account model.AccountID, err error) {
	code := renewCode(err)
	s.cfg.Log.Warn("push", "account", string(account), "failed", code, "error", errorText(err))
	if s.cfg.Journal != nil {
		s.cfg.Journal.NotePush(account, code)
	}
}

// errorText is err's text, "" for none.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// succeeded forgets the account's failures (the record keeps when mail last had it checked).
func (s *Service) succeeded(ctx context.Context, account model.AccountID) {
	if _, ok, err := s.cfg.Store.PushRetry(ctx, account); err != nil || !ok {
		return
	}
	_ = s.cfg.Store.SetPushRetry(ctx, store.PushRetry{Account: account})
}

// backoff is the wait after failures passing failures in a row.
func backoff(failures int) time.Duration {
	d := FirstWait
	for i := 1; i < failures && d < LongestWait; i++ {
		d *= 2
	}
	return min(d, LongestWait)
}

// retryAt is when the first account waiting after a passing failure may be tried again; zero for
// none.
func (s *Service) retryAt(ctx context.Context) time.Time {
	at, err := s.cfg.Store.NextPushRetry(ctx)
	if err != nil {
		return time.Time{}
	}
	return at
}
