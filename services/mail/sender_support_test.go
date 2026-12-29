// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"strconv"
)

// draftFrom is a local draft written from the address from.
func (h *harness) draftFrom(from mime.Address) model.MessageID {
	h.t.Helper()
	header := "alias" + strconv.FormatInt(freshDrafts.Add(1), 10) + "@example.org"
	b, err := mime.Write(mime.Outgoing{From: from, To: []mime.Address{{Email: "bo@example.org"}}, Subject: "Plans",
		TextBody: "See you at noon", Date: fixedNow, MessageID: header}, true)
	must(h.t, err)
	return h.localDraft(0, b, header)
}

func (h *harness) withAlias(list ...model.SenderAddress) {
	h.t.Helper()
	h.account.Addresses = list
	must(h.t, h.store.SaveAccount(ctx(), h.account))
}
