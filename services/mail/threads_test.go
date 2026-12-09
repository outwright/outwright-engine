// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// threadsIn is every thread told in the folder's events, in order.
func (r *recorder) threadsIn(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.threads })
}

// A move between folders tells both, each with its own unread count, and both name the moved
// message's thread (a thread list redraws that row).
func TestAMoveBroadcastsBothFoldersWithTheThread(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox, trash := h.folder(model.FolderInbox).ID, h.folder(model.FolderTrash).ID
	row := h.rows(model.FolderInbox)[0]
	before := len(r.mailEvents())
	_, err := c.Queue().Do(ctx(), model.Delete(row.ID))
	must(t, err)
	told := r.mailEvents()[before:]
	if len(told) != 2 || told[0].folder != inbox || told[1].folder != trash {
		t.Fatalf("told %+v", told)
	}
	for _, e := range told {
		if !slices.Equal(e.threads, []model.MessageID{row.ID}) {
			t.Errorf("folder %d: threads %v, want the moved message's", e.folder, e.threads)
		}
	}
	if told[0].unread != 0 || told[1].unread != 1 {
		t.Errorf("unread %d and %d", told[0].unread, told[1].unread)
	}
}

// A message expunged on the server is told removed with its thread, though its row is gone by then.
func TestASyncedRemovalCarriesItsThread(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	row := h.rows(model.FolderInbox)[0]
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{row.UID}, true))
	must(t, side.Expunge(ctx(), []uint32{row.UID}))
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.removed(inbox); !slices.Equal(got, []model.MessageID{row.ID}) {
		t.Fatalf("removed %v", got)
	}
	if got := r.threadsIn(inbox); !slices.Contains(got, row.ID) {
		t.Errorf("threads %v, want the removed message's", got)
	}
}

// A flag changed here is told with the message's thread.
func TestAChangedFlagCarriesItsThread(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	row := h.rows(model.FolderInbox)[0]
	before := len(r.mailEvents())
	_, err := c.Queue().Do(ctx(), model.SetRead(row.ID, true))
	must(t, err)
	told := r.mailEvents()[before:]
	if len(told) != 1 || told[0].folder != inbox || !slices.Equal(told[0].threads, []model.MessageID{row.ID}) {
		t.Fatalf("told %+v", told)
	}
}

// A thread is named by its first message: when that one goes, the broadcast names the thread by
// the old id (to drop the row) and by the first message left (the id the thread has now).
func TestRemovingAThreadsFirstMessageNamesItsNewFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Möte", id: "p@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Sv: Möte", id: "c@example.org", inReplyTo: "p@example.org"}.bytes(), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	rows := h.rows(model.FolderInbox)
	slices.SortFunc(rows, func(a, b model.MessageRow) int { return int(a.ID - b.ID) })
	first, left := rows[0], rows[1]
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{first.UID}, true))
	must(t, side.Expunge(ctx(), []uint32{first.UID}))
	c.RefreshShown(ctx(), AllInboxes())
	got := r.threadsIn(inbox)
	if !slices.Contains(got, first.ID) || !slices.Contains(got, left.ID) {
		t.Fatalf("threads %v, want %d (gone) and %d (the thread's id now)", got, first.ID, left.ID)
	}
}
