// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The queue's run, holding the account's turn, never waits for a connection that only work
// waiting for that turn could give back: with background work at its share (watching, and a sync
// holding its lease while it waits for the turn) and two of the owner's actions holding or
// waiting for leases until their turn, the queue's run still sends its changes, its sent copy
// filed through the upload lane, and a folder JMAP still numbers renumbered first.
func TestTheQueuesRunNeverWaitsOnWorkWaitingForItsTurn(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"a sent copy in the upload lane", "JMAP folders left"} {
		t.Run(shape, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(mail("to read"), "INBOX")
			data := draftData(t, "")
			serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
			s := h.budgetSyncer(3)
			inbox := h.folder(model.FolderInbox).ID
			unread := h.rows(model.FolderInbox)[0].ID
			switch shape {
			case "a sent copy in the upload lane":
				must(t, s.SyncFolder(ctx(), h.folder(model.FolderDrafts).ID))
				h.enqueue(model.Send(h.localDraft(serverDraft, data, "draft1@example.org")))
			default:
				must(t, h.store.SetJMAPFolder(ctx(), inbox, "mailbox-inbox"))
			}
			h.enqueue(model.SetRead(unread, true))
			b := s.brokerNow()
			watch, err := borrowed(t, b, RoleWatch, "INBOX")
			must(t, err)
			defer watch.Return(nil)

			// The queue's run is first in line for the turn; then a sync and two of the owner's
			// actions take their leases and wait for it.
			must(t, h.lock.Acquire(ctx()))
			ran := make(chan error, 1)
			go func() { ran <- s.RunActions(ctx()) }()
			wait.Until(t, "the queue's run to stand first in line for the turn", func() bool { return h.lock.Waiting() == 1 })
			others := make(chan error, 3)
			go func() { others <- s.SyncFolder(ctx(), inbox) }()
			go func() { _, err := s.Older(ctx(), inbox, 1); others <- err }()
			wait.Until(t, "the sync and the owner's action never took their leases", func() bool { open, _, _, _ := b.counts(); return open == 3 })
			go func() { _, err := s.Older(ctx(), inbox, 1); others <- err }()
			wait.Until(t, "the second owner's action to wait, for a connection or the turn", func() bool {
				return b.waiting() == 1 || h.lock.Waiting() == 4
			})
			h.lock.Release()

			must(t, wait.Recv(t, "the queue's run, which waited for a connection that only work waiting for its turn could give back", ran))
			for range 3 {
				must(t, <-others)
			}
			if len(h.pending()) != 0 {
				t.Errorf("%d changes left queued", len(h.pending()))
			}
			if shape == "a sent copy in the upload lane" && len(h.imap.Messages("Sent")) != 1 {
				t.Errorf("%d copies filed in Sent, want 1", len(h.imap.Messages("Sent")))
			}
		})
	}
}
