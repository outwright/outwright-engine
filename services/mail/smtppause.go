// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"errors"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// smtpPause is the name an SMTP server's pause goes by: the server and the user signing in to it,
// as an HTTP server's is the server and the credential.
func smtpPause(at lineconn.Endpoint, user string) string {
	return "smtp " + net.JoinHostPort(at.Host, strconv.Itoa(int(at.Port))) + " " + user
}

// pauses are the SMTP servers' pauses the run goes by.
func (h *queueHost) pauses() *retry.Waits {
	if h.smtpWaits != nil {
		return h.smtpWaits
	}
	return retry.Shared
}

// smtpPaused is whether the SMTP server's pause (name) still runs: the send then waits, not asking
// the server, and the queue runs again once the pause is over.
func (r *runner) smtpPaused(name string) bool {
	left := r.s.pauses().Left(name)
	if left <= 0 {
		return false
	}
	r.wakeAfter(left)
	return true
}

// noteSMTPAnswer tells the server's pause (name) how a send went: a 421 or 451 asks to wait
// (failure.AsksToWait), its pause set and the queue run again once it is over; any other answer
// of the server starts its next pause over.
func (r *runner) noteSMTPAnswer(name string, err error) {
	w := r.s.pauses()
	var se *smtp.Error
	switch {
	case err == nil:
		w.Answered(name)
	case !errors.As(err, &se) || se.Code == 0:
	case failure.AsksToWait(se, true):
		r.wakeAfter(w.BusyIn(retry.WithAccount(r.ctx, string(r.account.ID)), "smtp", name, cmp.Or(se.Command, "send"),
			strconv.Itoa(se.Code), 0))
	default:
		w.Answered(name)
	}
}

// wakeAfter has the queue run again once d is over (queueHost.held), rounded up to the second.
func (r *runner) wakeAfter(d time.Duration) {
	if r.s.held != nil {
		r.s.held(r.now.Add(d.Truncate(time.Second) + time.Second))
	}
}

// deferredSend is a send the SMTP server deferred: a 4xx answer, which took nothing.
func deferredSend(p store.PendingAction, err error) bool {
	var se *smtp.Error
	return p.Action.Kind == model.ActionSend && errors.As(err, &se) && se.Code >= 400 && se.Code <= 499
}

// deferSend settles a send the SMTP server deferred (any 4xx): its try counts at most once per
// deferredSendGap, it is not tried again before that gap is over (deferredWait), and after
// maxAttempts counted tries it is refused for the owner, as a refusal for good is, never dropped,
// and journaled as refused. Until then it waits for a later run, journaled as passing. The
// deferral is the message's, never the account's sync's: only a server asking to wait (421, 451)
// is the run's refusal, which holds back what else it would be asked now.
func (r *runner) deferSend(p store.PendingAction, err error) (refusal error, ferr error) {
	st, target := r.s.store, p.Action.Target()
	se := asSync(err)
	deferrals, nerr := st.NoteDeferredSend(r.ctx, p.ID, r.now, deferredSendGap, se.Code())
	if nerr != nil && !errors.Is(nerr, store.ErrNoSuchAction) {
		return nil, storeErr(nerr)
	}
	if nerr != nil || deferrals < maxAttempts {
		r.blocked[target] = true
		r.noteDeferredSend(se, model.FailurePassing)
		r.wakeAfter(deferredSendGap)
		if asksToWait(err) {
			return err, nil
		}
		return nil, nil
	}
	if err := st.RefuseSend(r.ctx, p.ID, target, model.MessageRefused); err != nil {
		return nil, storeErr(err)
	}
	r.noteDeferredSend(se, model.FailureRefused)
	if r.refusedSend == nil {
		r.refusedSend = se
	}
	return nil, nil
}

// noteDeferredSend notes a deferred send in the journal by its code: passing while it waits for
// its next try, refused once given up.
func (r *runner) noteDeferredSend(se *SyncError, class model.FailureClass) {
	if r.s.journal != nil {
		r.s.journal.NoteSend(r.account.ID, se.Code(), class)
	}
}

// deferredWait is how long the send still waits before its next try after its server deferred it
// (deferredSendGap from its last counted deferral); 0 when it is due, or was never deferred. A
// clock gone back makes it due.
func (r *runner) deferredWait(p store.PendingAction) (time.Duration, error) {
	at, deferred, err := r.s.store.SendDeferredAt(r.ctx, p.ID)
	if err != nil {
		return 0, storeErr(err)
	}
	if !deferred || r.now.Before(at) {
		return 0, nil
	}
	return max(0, deferredSendGap-r.now.Sub(at)), nil
}

// sendHold is an account's sending held for the owner: its submission server failed in a way only
// the owner can settle (its setup: a certificate that does not verify, STARTTLS not offered, data
// before TLS, encryption required, a sign-in it will not take as made). The sends stay queued and
// the server is not asked again until the owner acts on the accounts (lift); receiving goes on.
type sendHold struct{ held atomic.Bool }

// ownSendHold is h, or a hold of the syncer's own for nil.
func ownSendHold(h *sendHold) *sendHold {
	if h == nil {
		return &sendHold{}
	}
	return h
}

func (h *sendHold) hold() {
	if h != nil {
		h.held.Store(true)
	}
}

func (h *sendHold) lift() {
	if h != nil {
		h.held.Store(false)
	}
}

func (h *sendHold) on() bool { return h != nil && h.held.Load() }

// sendSetupFault is a send's failure that is its submission server's setup, the owner's to settle
// (failure.Of the SMTP error is FailureOwner): it holds the sending, never the message.
func sendSetupFault(p store.PendingAction, err error) bool {
	var se *smtp.Error
	return p.Action.Kind == model.ActionSend && errors.As(err, &se) && failure.Of(se) == model.FailureOwner
}
