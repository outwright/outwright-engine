// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

const (
	// maxPayload is the longest push payload read; the relay's is under 200 bytes.
	maxPayload = 4 * 1024
	// maxSubscriptionID is the longest subscription id taken from a payload.
	maxSubscriptionID = 128
)

// Refresher brings one account's Inbox and alerting folders in step until deadline: the engine's
// one-shot refresh of a push (mail.Coordinator.RefreshAlerting), which answers mail.ErrRunning on an engine whose sync runs.
type Refresher interface {
	RefreshAlerting(ctx context.Context, account model.AccountID, deadline time.Time) (mail.AccountRefresh, error)
}

// Received is what a push brought: the account its subscription is for, whether any account has
// it, why it came to what it did, and the new mail it claimed (the Inbox's and the alerting
// folders'), oldest first.
type Received struct {
	Account model.AccountID
	Known   bool
	Why     Why
	Mail    []model.MessageRow
}

// SubscriptionOf is the subscription id of the relay's push payload
// ({"aps": …, "s": "<subscription id>"}); "" for a payload that carries none. The payload carries
// no mail data and nothing encrypted: the mail server's body stays at the relay.
func SubscriptionOf(payload []byte) string {
	if len(payload) > maxPayload {
		return ""
	}
	var p struct {
		S string `json:"s"`
	}
	if json.Unmarshal(payload, &p) != nil || len(p.S) > maxSubscriptionID {
		return ""
	}
	return p.S
}

// Received handles a push for the notification extension: it finds the account the payload's
// subscription is for, fetches that account's Inbox and alerting folders until budget runs out
// (nothing else: no other folder, no other account), and claims the unread mail there that came
// above the account's push marks. Never fails: whatever goes wrong, or the budget running out,
// claims only the folders brought fully in step (the Inbox first) and says why, so the marks of
// the others stay below mail not fetched. A subscription no account has fetches nothing. Beside
// the fetch, the subscription's server side is renewed when that is due (RenewIfDue), within the
// budget and without being waited for.
func (s *Service) Received(ctx context.Context, payload []byte, budget time.Duration) Received {
	id := SubscriptionOf(payload)
	if id == "" {
		return Received{Why: WhyUnknownSubscription}
	}
	r, ok, err := s.Registration(ctx, id)
	if err != nil {
		// The store failing is no subscription gone: the extension must not take it as one.
		return Received{Why: WhyServerFailed}
	}
	if !ok {
		return Received{Why: WhyUnknownSubscription}
	}
	out := Received{Account: r.Account.ID, Known: true}
	deadline := time.Now().Add(budget)
	within, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// The renewal runs beside the fetch and past the answer, until the budget runs out: a slow
	// mail server holds back no notice.
	renewing, stop := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	if !s.beside(func() {
		defer stop()
		s.RenewIfDue(renewing, id)
	}) {
		stop()
	}
	if err := s.markIfNew(ctx, r.Account.ID); err != nil {
		out.Why = WhyServerFailed
		return out
	}
	refreshed, why := s.refresh(within, r.Account.ID, deadline)
	var rows []model.MessageRow
	switch {
	case why == "":
		rows, err = s.cfg.Store.ClaimNew(ctx, r.Account.ID, store.MarkPushes, s.cfg.Now())
	case len(refreshed.Synced) > 0:
		// Cut short or failing after the Inbox: what was brought in step is told, the rest is
		// left below its mark for the next push.
		rows, err = s.cfg.Store.ClaimNewIn(ctx, r.Account.ID, store.MarkPushes, s.cfg.Now(), refreshed.Synced)
	default:
		out.Why = why
		return out
	}
	if err != nil {
		out.Why = WhyServerFailed
		return out
	}
	out.Mail, out.Why = rows, WhyFound
	if len(rows) == 0 {
		out.Why = cmp.Or(why, WhyNothingNew)
	}
	return out
}

// Shown notes in the journal what the notification extension showed for a push and why: by the
// account the payload's subscription is for, by the subscription's fingerprint when no account
// has it. A payload that names no subscription is no push of ours, and is not noted.
func (s *Service) Shown(ctx context.Context, payload []byte, why Why, shown Shown) {
	id := SubscriptionOf(payload)
	if id == "" {
		return
	}
	var account model.AccountID
	if r, ok, _ := s.Registration(ctx, id); ok {
		account = r.Account.ID
	}
	NoticeLog{Journal: s.cfg.Journal}.Note(account, id, why, shown)
}

// markIfNew starts the account's push mark at its newest Inbox mail when it has none.
func (s *Service) markIfNew(ctx context.Context, account model.AccountID) error {
	on, err := s.cfg.Store.HasMark(ctx, account, store.MarkPushes)
	if err != nil || on {
		return err
	}
	return s.cfg.Store.MarkNewest(ctx, account, store.MarkPushes, s.cfg.Now())
}

// refresh fetches the account's mail until deadline, and answers why it did not, "" when it did.
// A refresh that stops answering is not waited for past the deadline; it ends on its own, its
// context ended, and Close waits for it. A service closing starts none: out of time. An engine
// whose sync runs keeps the Inbox itself: nothing to fetch then.
func (s *Service) refresh(ctx context.Context, account model.AccountID, deadline time.Time) (mail.AccountRefresh, Why) {
	if s.cfg.Refresh == nil {
		return mail.AccountRefresh{}, WhyServerFailed
	}
	type answer struct {
		r   mail.AccountRefresh
		why Why
	}
	done := make(chan answer, 1)
	if !s.beside(func() {
		r, err := s.cfg.Refresh.RefreshAlerting(ctx, account, deadline)
		done <- answer{r, refreshWhy(r, err)}
	}) {
		return mail.AccountRefresh{}, WhyOutOfTime
	}
	select {
	case a := <-done:
		return a.r, a.why
	case <-ctx.Done():
		select {
		case a := <-done:
			return a.r, a.why
		default:
			return mail.AccountRefresh{}, WhyOutOfTime
		}
	}
}

func refreshWhy(r mail.AccountRefresh, err error) Why {
	switch {
	case errors.Is(err, mail.ErrRunning):
		return ""
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return WhyOutOfTime
	case err != nil:
		return WhyServerFailed
	case r.Incomplete:
		return WhyOutOfTime
	case r.Failed && signingIn(r.Code):
		return WhySignInFailed
	case r.Failed:
		return WhyServerFailed
	}
	return ""
}

// signingIn is whether a sync failure's code is signing in failing: the credentials, their
// refusal, or no way through to the server.
func signingIn(code string) bool {
	switch code {
	case "imap.authentication_failed", "graph.unauthorized", "no_password", "no_password_yet", "needs_sign_in", "never_signed_in",
		"secrets":
		return true
	}
	return strings.HasPrefix(code, "imap.net.")
}
