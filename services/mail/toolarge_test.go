// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// A folder too large to renumber on a move back to IMAP keeps what it holds and holds up nothing
// else: the other folders are renumbered, the owner's change in one of them reaches the server, and
// the large folder's mail is all still held.
func TestAFolderTooLargeToRenumberHoldsUpNothingElse(t *testing.T) {
	m := newMoving(t)
	m.imap.AddFolder("Projects", "")
	m.srv.AddMailbox("Projects", "")
	for i := range 5 {
		m.both("INBOX", "Inbox", msg{subject: "inbox " + strconv.Itoa(i), id: "i" + strconv.Itoa(i) + "@example.org"}.bytes(), daysAgo(2), "")
	}
	m.both("Projects", "Projects", msg{subject: "plan", id: "p@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	must(t, m.store.SetFolderSyncMode(ctx(), m.folderAt("Projects").ID, store.ModeKept))
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	projects := m.folderAt("Projects")
	if got := subjects(m.rowsIn(projects.ID)); !slices.Equal(got, []string{"plan"}) {
		t.Fatalf("Projects holds %v over JMAP", got)
	}

	// The Inbox's five are more than a renumbering takes; Projects' one is not.
	page, pages := renumberPage, maxRenumberPages
	renumberPage, maxRenumberPages = 2, 1
	t.Cleanup(func() { renumberPage, maxRenumberPages = page, pages })
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	_ = c.DecideProtocols(ctx())
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	m.enqueue(model.SetRead(m.rowsIn(projects.ID)[0].ID, true))
	s, _ := c.Syncer(m.account.ID)
	if err := s.(*Syncer).RunActions(ctx()); err != nil {
		t.Fatalf("the owner's change in Projects waited for the Inbox too large to renumber: %v", err)
	}
	seen := slices.ContainsFunc(m.imap.Messages("Projects"), func(x imapserver.Message) bool { return slices.Contains(x.Flags, `\Seen`) })
	if !seen {
		t.Error("the mark-read in Projects did not reach the server")
	}
	if got := len(m.rows(model.FolderInbox)); got != 5 {
		t.Errorf("the Inbox too large to renumber holds %d of its 5", got)
	}
}
