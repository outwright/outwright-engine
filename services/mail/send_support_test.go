// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"github.com/outwright/outwright-engine/model"
	"strconv"
)

// bodiless is a draft row with no body kept here.
func (h *harness) bodiless() model.MessageID {
	h.t.Helper()
	header := "bodiless" + strconv.FormatInt(freshDrafts.Add(1), 10) + "@example.org"
	ids, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderDrafts).ID, []model.MessageRow{{
		Thread: model.ThreadID(header), From: model.Address{Email: "jk@example.org"},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: header,
	}})
	must(h.t, err)
	return ids[0]
}
