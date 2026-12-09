// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// sentFrom keeps a message the owner sent from address in thread s1@example.org.
func (h *harness) sentFrom(address string) model.ThreadID {
	h.t.Helper()
	_, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderSent).ID, []model.MessageRow{{
		UID: 1, Thread: "s1@example.org", From: model.Address{Email: address},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: "s1@example.org",
	}})
	must(h.t, err)
	return "s1@example.org"
}

// A reply in a thread the owner wrote to from another of the account's addresses is a thread the
// owner took part in, so it lands in Focused.
func TestOwnerTookPartFromOtherOwnAddress(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.account.Addresses = []model.SenderAddress{{Email: "Alias@example.org"}}
	must(t, h.store.SaveAccount(ctx(), h.account))
	h.imap.Deliver(msg{subject: "Re: Plans", from: "carl@lists.example", id: "r1@example.org", inReplyTo: "s1@example.org", list: true}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	h.sentFrom("alias@example.org")
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	for _, r := range h.rows(model.FolderInbox) {
		if r.InboxClass != model.InboxFocused {
			t.Errorf("%q is %s", r.Subject, r.InboxClass)
		}
	}
}

// A thread that could not be read is not remembered as one the owner never took part in: the next
// message of it reads it again.
func TestThreadReadErrorIsNotCached(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	thread := h.sentFrom("jk@example.org")
	b, err := buildRows(ctx(), h.store, h.account, h.folder(model.FolderInbox))
	must(t, err)
	ended, cancel := context.WithCancel(ctx())
	cancel()
	_ = b.ownerTookPart(ended, thread)
	if !b.ownerTookPart(ctx(), thread) {
		t.Error("a failed read was kept as the answer")
	}
}
