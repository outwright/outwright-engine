// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strconv"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// overJMAPThenBack is an account moved to JMAP whose Inbox holds a mail that came over JMAP
// ("over jmap", numbered by JMAP otherwise than IMAP numbers it, with its body and opened mark, its
// Email id not IMAP's EMAILID),
// then kept on IMAP with the Inbox not yet renumbered (a move back cut short), the engine stopped.
func overJMAPThenBack(t *testing.T) (*moving, model.MessageRow) {
	m := newMoving(t)
	m.imap.OfferObjectID()
	hello := msg{subject: "hello", id: "a@example.org", date: daysAgo(3)}.bytes()
	uid := m.imap.Deliver(hello, "INBOX")
	m.srv.DeliverAs("M"+strconv.FormatUint(m.imap.EmailID("INBOX", uid), 16), "Inbox", hello, daysAgo(3))
	// Only on IMAP, and older than the sync window: its uid sets IMAP's numbers apart from JMAP's.
	m.imap.Deliver(msg{subject: "long ago", id: "old@example.org", date: daysAgo(400)}.bytes(), "INBOX")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	later := msg{subject: "over jmap", id: "b@example.org", date: daysAgo(1)}.bytes()
	uid = m.imap.Deliver(later, "INBOX")
	// A server whose ids across folders differ between its protocols: the mail matches by its
	// Message-ID alone.
	m.srv.DeliverAs("J-later", "Inbox", later, daysAgo(1))
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	row := m.row(model.FolderInbox, "over jmap")
	if row.UID == uid {
		t.Fatalf("JMAP numbered the mail %d as IMAP does: the test needs them apart", uid)
	}
	must(t, m.store.SetBody(ctx(), row.ID, later, store.BodyFacts{}))
	must(t, m.store.MarkOpened(ctx(), []model.MessageID{row.ID}, fixedNow))
	c.Stop()
	must(t, m.store.ChangeAccount(ctx(), m.account.ID, func(a model.Account) (model.Account, error) {
		a.MailVia = model.MailViaIMAP
		return a, nil
	}))
	return m, m.row(model.FolderInbox, "over jmap")
}

// kept checks the mail that came over JMAP is held once in the Inbox after the move back, as the
// same row with its body.
func (m *moving) kept(t *testing.T, was model.MessageRow) {
	t.Helper()
	var rows []model.MessageRow
	for _, r := range m.rows(model.FolderInbox) {
		if r.Subject == "over jmap" {
			rows = append(rows, r)
		}
	}
	if len(rows) != 1 || rows[0].ID != was.ID || !rows[0].HasBody {
		t.Fatalf("the mail that came over JMAP is held as %+v after the move back, was row %d with its body", rows, was.ID)
	}
}

// A server search in a folder still numbered by JMAP (the move back not done) brings in nothing
// there: the mail it finds is not held twice, and the move back keeps the row JMAP held with its
// body and opened mark.
func TestASearchBeforeTheMoveBackLosesNothing(t *testing.T) {
	t.Parallel()
	m, was := overJMAPThenBack(t)
	s := m.syncer()
	inbox := []model.FolderID{m.folder(model.FolderInbox).ID}
	if _, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"over jmap"}, Folders: inbox}, 10); err != nil {
		t.Fatal(err)
	}
	again, _ := m.coordinator()
	again.RefreshAll(ctx())
	must(t, again.LastError(m.account.ID))
	m.kept(t, was)
}

// A server search while the move back renumbers the folder brings in nothing the renumbering then
// drops: every message it answers is still held once the move is done.
func TestASearchDuringTheMoveBackLosesNothing(t *testing.T) {
	t.Parallel()
	m, was := overJMAPThenBack(t)
	// The move back's SEARCH of the Inbox is held at the server while the search runs.
	m.imap.HoldNextSearch()
	again, _ := m.coordinator()
	moved := make(chan struct{})
	go func() {
		again.RefreshAll(ctx())
		close(moved)
	}()
	wait.Until(t, "the move back to ask the server for the Inbox's uids", func() bool { return m.imap.Held() == 1 })
	found, err := m.syncer().SearchServer(ctx(), ServerQuery{Subject: []string{"over jmap"}}, 10)
	must(t, err)
	m.imap.ReleaseSearches()
	wait.Recv(t, "the move back", moved)
	must(t, again.LastError(m.account.ID))
	for _, id := range found {
		if _, ok := m.message(id); !ok {
			t.Errorf("the search answered message %d, which the move back then dropped", id)
		}
	}
	m.kept(t, was)
}

// A plain NO to the move back's SELECT (no NONEXISTENT: the folder locked, a server's own reason) drops
// nothing: the folder stays numbered by JMAP, and the next sync renumbers it, keeping its rows.
func TestARefusedSelectDuringTheMoveBackDropsNothing(t *testing.T) {
	t.Parallel()
	m, was := overJMAPThenBack(t)
	m.imap.Refuse("SELECT", "INBOX", "NO", 1)
	again, _ := m.coordinator()
	again.RefreshAll(ctx())
	if _, ok := m.message(was.ID); !ok {
		t.Fatal("a refused SELECT dropped the Inbox's mail")
	}
	again.RefreshAll(ctx())
	must(t, again.LastError(m.account.ID))
	m.kept(t, was)
}

// overIMAPThenJMAP is an account whose Inbox holds a mail that came over IMAP ("hello", with its
// body and opened mark), then moved to JMAP with its folders matched but the Inbox's mail not
// yet (a move cut short); a JMAP syncer of it.
func overIMAPThenJMAP(t *testing.T) (*moving, model.MessageRow, *JMAPSyncer) {
	m := newMoving(t)
	hello := msg{subject: "hello", id: "a@example.org", date: daysAgo(3)}.bytes()
	m.both("INBOX", "Inbox", hello, daysAgo(3), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	row := m.row(model.FolderInbox, "hello")
	must(t, m.store.SetBody(ctx(), row.ID, hello, store.BodyFacts{}))
	must(t, m.store.MarkOpened(ctx(), []model.MessageID{row.ID}, fixedNow))
	c.Stop()
	must(t, m.store.ChangeAccount(ctx(), m.account.ID, func(a model.Account) (model.Account, error) {
		a.MailVia = model.MailViaJMAP
		return a, nil
	}))
	a, err := m.store.Account(ctx(), m.account.ID)
	must(t, err)
	s := NewJMAPSyncer(Config{Account: a, Store: m.store, Accounts: m.accounts, Lock: m.lock,
		Now: func() time.Time { return fixedNow }, Journal: m.journal})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	return m, m.row(model.FolderInbox, "hello"), s
}

// A server search in a folder whose mail held from IMAP is not matched yet (the move to JMAP not
// done) brings in nothing there: the mail it finds is not held twice, and the match keeps the row
// IMAP held with its body and opened mark.
func TestASearchBeforeTheMoveToJMAPLosesNothing(t *testing.T) {
	t.Parallel()
	m, was, s := overIMAPThenJMAP(t)
	if _, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"hello"}}, 10); err != nil {
		t.Fatal(err)
	}
	must(t, s.SyncFolder(ctx(), m.folder(model.FolderInbox).ID))
	var rows []model.MessageRow
	for _, r := range m.rows(model.FolderInbox) {
		if r.Subject == "hello" {
			rows = append(rows, r)
		}
	}
	if len(rows) != 1 || rows[0].ID != was.ID || !rows[0].HasBody {
		t.Fatalf("the mail that came over IMAP is held as %+v after the move, was row %d with its body", rows, was.ID)
	}
}
