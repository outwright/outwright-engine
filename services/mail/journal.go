// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// noteSend notes a send that ran: one the server took (""), or its own refusal for good, which
// settles the send too.
func (r *runner) noteSend(p store.PendingAction, done bool) {
	if p.Action.Kind != model.ActionSend || !done || r.unsent || r.s.journal == nil {
		return
	}
	r.s.journal.NoteSend(r.account.ID, r.sendCode, model.FailureRefused)
}

// noteFailedSend notes a send that failed, by its code and its class: refused for good, or how
// what keeps it queued stands.
func (r *runner) noteFailedSend(p store.PendingAction, err error) {
	if p.Action.Kind != model.ActionSend || r.s.journal == nil {
		return
	}
	class := failure.Of(err)
	if refusesSend(p, err) {
		class = model.FailureRefused
	}
	r.s.journal.NoteSend(r.account.ID, asSync(err).Code(), class)
}
