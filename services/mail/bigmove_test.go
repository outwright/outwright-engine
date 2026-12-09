// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// bigWindow makes a folder of more than n messages large: maxJMAPWindow is n for the test.
func bigWindow(t *testing.T, n int) {
	t.Helper()
	was := maxJMAPWindow
	maxJMAPWindow = n
	t.Cleanup(func() { maxJMAPWindow = was })
}

// tenInBoth delivers ten messages to both protocols' Inbox, a day apart; their subjects.
func (m *moving) tenInBoth() []string {
	var subjects []string
	for i := range 10 {
		subject := "letter " + strconv.Itoa(i)
		at := daysAgo(float64(1 + i))
		m.both("INBOX", "Inbox", msg{subject: subject, id: "l" + strconv.Itoa(i) + "@example.org", date: at}.bytes(), at, "")
		subjects = append(subjects, subject)
	}
	return subjects
}

// A folder larger than a round has every message held from IMAP matched to its Email, round after
// round, none left without one.
func TestABigFolderIsMatchedWhole(t *testing.T) {
	bigWindow(t, 3)
	m := newMoving(t)
	subjects := m.tenInBoth()
	c, _ := m.coordinator()
	m.imapSynced(c)
	before := map[string]model.MessageID{}
	for _, s := range subjects {
		before[s] = m.row(model.FolderInbox, s).ID
	}
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	for range 6 {
		c.RefreshAll(ctx())
		must(t, c.LastError(m.account.ID))
	}
	for _, s := range subjects {
		row := m.row(model.FolderInbox, s)
		if row.ID != before[s] {
			t.Errorf("%s is row %d, was %d", s, row.ID, before[s])
		}
		if _, _, ok, err := m.store.JMAPIDOf(ctx(), row.ID); err != nil || !ok {
			t.Errorf("%s has no Email id (%v)", s, err)
		}
	}
}

// A change queued on a message not matched to its Email yet waits for the match: it is never
// taken as done without reaching the server.
func TestAChangeOnAMessageNotMatchedYetWaits(t *testing.T) {
	bigWindow(t, 3)
	m := newMoving(t)
	subjects := m.tenInBoth()
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.imap.Stop() // the change goes over JMAP
	oldest := m.row(model.FolderInbox, subjects[len(subjects)-1])
	m.enqueue(model.SetRead(oldest.ID, true))
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	for range 6 {
		c.RefreshAll(ctx())
	}
	s, _ := c.Syncer(m.account.ID)
	_ = s.RunActions(ctx())
	id, _, ok, err := m.store.JMAPIDOf(ctx(), oldest.ID)
	must(t, err)
	if !ok {
		t.Fatal("the oldest is not matched")
	}
	e, _ := m.email(id)
	if !slices.Contains(e.Keywords, "$seen") || len(m.pending()) != 0 {
		t.Fatalf("the read mark did not reach the server (%v), %d queued", e.Keywords, len(m.pending()))
	}
}

// Back over IMAP, a folder larger than a round keeps every message's row.
func TestABigFolderMovesBackWhole(t *testing.T) {
	bigWindow(t, 3)
	m := newMoving(t)
	subjects := m.tenInBoth()
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	for range 6 {
		c.RefreshAll(ctx())
	}
	before := map[string]model.MessageID{}
	for _, s := range subjects {
		before[s] = m.row(model.FolderInbox, s).ID
	}
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	for _, s := range subjects {
		if got := m.row(model.FolderInbox, s); got.ID != before[s] {
			t.Errorf("%s is row %d over IMAP again, was %d", s, got.ID, before[s])
		}
	}
}

// A round whose messages lie far apart, none of them on the server any more, is not cut short
// sync after sync: its span is narrowed until each part's Emails can be read whole, so the
// messages the server no longer has go, and the change waiting on one of them is settled.
func TestASparseRoundStillResolves(t *testing.T) {
	bigWindow(t, 3)
	m := newMoving(t)
	m.imap.Deliver(msg{subject: "gone new", id: "gn@example.org", date: daysAgo(1)}.bytes(), "INBOX")
	m.imap.Deliver(msg{subject: "gone old", id: "go@example.org", date: daysAgo(25)}.bytes(), "INBOX")
	// More Emails between them than a round's span reads (four rounds' worth), on JMAP alone.
	for i := range 14 {
		at := daysAgo(float64(3 + i))
		m.srv.DeliverAt("Inbox", msg{subject: "between " + strconv.Itoa(i), id: "b" + strconv.Itoa(i) + "@example.org", date: at}.bytes(), at)
	}
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.imap.Stop() // the change goes over JMAP
	m.enqueue(model.SetRead(m.row(model.FolderInbox, "gone new").ID, true))
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	for range 6 {
		c.RefreshAll(ctx())
	}
	s, _ := c.Syncer(m.account.ID)
	_ = s.RunActions(ctx())
	for _, r := range m.rows(model.FolderInbox) {
		if r.Subject == "gone new" || r.Subject == "gone old" {
			t.Errorf("%q, which the server no longer has, is still held", r.Subject)
		}
	}
	if n := len(m.pending()); n != 0 {
		t.Errorf("%d changes still queued on a message the server no longer has", n)
	}
}

// A folder larger than a round has its remaining rounds matched without waiting for the next
// poll: once the move is done, every message held from IMAP has its Email, so its body comes when
// opened and the changes queued on it go.
func TestABigFolderIsMatchedWithoutWaitingForThePoll(t *testing.T) {
	bigWindow(t, 3)
	m := newMoving(t)
	subjects := m.tenInBoth()
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	for _, s := range subjects {
		if _, _, ok, err := m.store.JMAPIDOf(ctx(), m.row(model.FolderInbox, s).ID); err != nil || !ok {
			t.Errorf("%s has no Email id after the move (%v)", s, err)
		}
	}
}
