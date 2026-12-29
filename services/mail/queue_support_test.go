// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strconv"
	"sync/atomic"
	"testing"

	"errors"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
	"slices"
)

// draftData is a draft as the composer writes it: To Bo, Cc Cy, Bcc Dee.
func draftData(t testing.TB, messageID string) []byte {
	t.Helper()
	if messageID == "" {
		messageID = "draft1@example.org"
	}
	b, err := mime.Write(mime.Outgoing{
		From: mime.Address{Name: "Göran", Email: "jk@example.org"},
		To:   []mime.Address{{Name: "Bo", Email: "bo@example.org"}}, Cc: []mime.Address{{Email: "cy@example.org"}},
		Bcc: []mime.Address{{Email: "dee@example.org"}}, Subject: "Plans", TextBody: "See you at noon",
		Date: fixedNow, MessageID: messageID,
	}, true)
	must(t, err)
	return b
}

// localDraft is a draft row in Drafts numbered uid (0: never saved to the server), holding data.
func (h *harness) localDraft(uid uint32, data []byte, header string) model.MessageID {
	h.t.Helper()
	drafts := h.folder(model.FolderDrafts)
	ids, err := h.store.UpsertMessages(ctx(), drafts.ID, []model.MessageRow{{
		UID: uid, Thread: "draft1@example.org", From: model.Address{Email: "jk@example.org"},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: header,
	}})
	must(h.t, err)
	h.keepBody(nil, ids[0], data)
	return ids[0]
}

func (h *harness) draft(uid uint32) model.MessageID {
	return h.localDraft(uid, draftData(h.t, ""), "draft1@example.org")
}

func (h *harness) message(id model.MessageID) (model.MessageRow, bool) {
	h.t.Helper()
	r, err := h.store.Message(ctx(), id)
	if errors.Is(err, store.ErrNoSuchMessage) {
		return model.MessageRow{}, false
	}
	must(h.t, err)
	return r, true
}

func texts(msgs []imapserver.Message) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Data))
	}
	return out
}

// renumberedUnder deletes uid from the folder elsewhere, delivers a bystander and renumbers it.
func (h *harness) renumberedUnder(folder string, uid uint32, validity uint32) {
	side := h.side(folder)
	must(h.t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{uid}, true))
	must(h.t, side.Expunge(ctx(), []uint32{uid}))
	side.Logout(ctx())
	h.imap.Deliver(msg{subject: "bystander", id: "c@example.org"}.bytes(), folder)
	h.imap.Renumber(folder, validity)
}

// flagsIn is the flags of the one message in path on the server.
func (h *harness) flagsIn(path string) []string {
	h.t.Helper()
	msgs := h.imap.Messages(path)
	if len(msgs) != 1 {
		h.t.Fatalf("%d messages in %s", len(msgs), path)
	}
	return msgs[0].Flags
}

func hasKeywords(flags []string, on []string, off []string) bool {
	for _, k := range on {
		if !slices.Contains(flags, k) {
			return false
		}
	}
	for _, k := range off {
		if slices.Contains(flags, k) {
			return false
		}
	}
	return true
}

var freshDrafts atomic.Int64

// fresh is a new local draft, its own message: never the row of a draft or a sent message made before.
func (h *harness) fresh() model.MessageID {
	h.t.Helper()
	id := "fresh" + strconv.FormatInt(freshDrafts.Add(1), 10) + "@example.org"
	return h.localDraft(0, draftData(h.t, id), id)
}
