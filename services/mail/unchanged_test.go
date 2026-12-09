// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// A folder whose server says nothing was added or removed since its last sync held everything
// (the same UIDVALIDITY, EXISTS and UIDNEXT: RFC 3501 › 2.3.1.1, an expunge lowers EXISTS and a
// new message raises UIDNEXT) is synced without asking the server again which of the held are
// left or which are in the window: on a server without QRESYNC (Gmail) those were ten round trips
// a sync. What did change is still found.
func TestAnUnchangedFolderIsNotAskedAgainWhatItHolds(t *testing.T) {
	t.Parallel()
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			gone := h.imap.Deliver(mail("deleted elsewhere"), "INBOX")
			h.imap.Deliver(mail("kept"), "INBOX")
			s := h.synced()
			inbox := h.folder(model.FolderInbox).ID
			must(t, s.SyncFolder(ctx(), inbox))
			h.imap.ForgetServedCommands()
			must(t, s.SyncFolder(ctx(), inbox))
			if n := countServed(h.imap.ServedCommands(), "UID SEARCH"); n != 0 {
				t.Errorf("%d searches of an unchanged folder: %q", n, h.imap.ServedCommands())
			}
			// One removed and one come: EXISTS the same, UIDNEXT not.
			side := h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{gone}, true))
			must(t, side.Expunge(ctx(), []uint32{gone}))
			side.Logout(ctx())
			come := h.imap.Deliver(mail("come since"), "INBOX")
			must(t, s.SyncFolder(ctx(), inbox))
			var uids []uint32
			for _, r := range h.rows(model.FolderInbox) {
				uids = append(uids, r.UID)
			}
			if slices.Contains(uids, gone) || !slices.Contains(uids, come) || len(uids) != 2 {
				t.Errorf("held %v after one removed (%d) and one come (%d)", uids, gone, come)
			}
		})
	}
}

// A window made wider brings in the older mail it now holds, though the folder is unchanged.
func TestAWiderWindowBringsInOlderMailOfAnUnchangedFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferCondstoreOnly()
	must(t, h.store.SetSyncWindowDays(ctx(), 30))
	h.imap.Deliver(msg{subject: "older", date: daysAgo(60)}.bytes(), "INBOX")
	h.imap.Deliver(mail("recent"), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	if n := len(h.rows(model.FolderInbox)); n != 1 {
		t.Fatalf("held %d in 30 days", n)
	}
	must(t, h.store.SetSyncWindowDays(ctx(), 90))
	must(t, s.SyncFolder(ctx(), inbox))
	if n := len(h.rows(model.FolderInbox)); n != 2 {
		t.Fatalf("held %d once the window is 90 days", n)
	}
}

// A message the store lost while the server kept it (removed here only) comes back with the next
// sync, though the folder is unchanged on the server.
func TestAMessageLostHereComesBackFromAnUnchangedFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferCondstoreOnly()
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.Deliver(mail("two"), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	must(t, h.store.RemoveMessage(ctx(), h.rows(model.FolderInbox)[0].ID))
	must(t, s.SyncFolder(ctx(), inbox))
	if n := len(h.rows(model.FolderInbox)); n != 2 {
		t.Fatalf("held %d", n)
	}
}

// A message marked \Deleted on the server leaves the store; with the mark taken off again (no
// expunge, so EXISTS and UIDNEXT stay) it comes back with the next sync.
func TestAMessageUndeletedOnTheServerComesBack(t *testing.T) {
	t.Parallel()
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			uid := h.imap.Deliver(mail("undeleted"), "INBOX")
			h.imap.Deliver(mail("kept"), "INBOX")
			s := h.synced()
			inbox := h.folder(model.FolderInbox).ID
			must(t, s.SyncFolder(ctx(), inbox))
			mark := func(on bool) {
				t.Helper()
				side := h.side("INBOX")
				must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{uid}, on))
				side.Logout(ctx())
				must(t, s.SyncFolder(ctx(), inbox))
				must(t, s.SyncFolder(ctx(), inbox))
			}
			mark(true)
			if n := len(h.rows(model.FolderInbox)); n != 1 {
				t.Fatalf("held %d with one marked deleted", n)
			}
			mark(false)
			if n := len(h.rows(model.FolderInbox)); n != 2 {
				t.Fatalf("held %d once the mark is off", n)
			}
		})
	}
}
