// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func (h *harness) older(s *Syncer, folder model.FolderID) bool {
	h.t.Helper()
	more, err := s.Older(ctx(), folder, 1)
	must(h.t, err)
	return more
}

// OlderMailTests.olderMailComesAPageAtATimeNewestFirst
func TestOlderMailComesAPageAtATimeNewestFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "this week", date: daysAgo(2)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "three months", date: daysAgo(100)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "seven months", date: daysAgo(200)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "eight years", date: daysAgo(3_000)}.bytes(), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"this week"}) {
		t.Fatalf("inbox = %v", got)
	}
	if !h.older(s, inbox) {
		t.Error("nothing more after three months")
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"this week", "three months"}) {
		t.Fatalf("inbox = %v", got)
	}
	if !h.older(s, inbox) {
		t.Error("nothing more after seven months")
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"seven months", "this week", "three months"}) {
		t.Fatalf("inbox = %v", got)
	}
	if h.older(s, inbox) {
		t.Error("more after the oldest")
	}
	if n := len(h.rows(model.FolderInbox)); n != 4 {
		t.Errorf("%d rows", n)
	}
	if h.older(s, inbox) || len(h.rows(model.FolderInbox)) != 4 {
		t.Error("more after everything")
	}
}

// OlderMailTests.mailAlreadyHeldIsNotFetchedAgainAndDoesNotStopThePaging
func TestMailAlreadyHeldDoesNotStopThePaging(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "found by a search", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "older still", date: daysAgo(500)}.bytes(), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	_, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"found by a search"}}, 5)
	must(t, err)
	if n := len(h.rows(model.FolderInbox)); n != 1 {
		t.Fatalf("%d rows", n)
	}
	if h.older(s, inbox) {
		t.Error("more after everything")
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"found by a search", "older still"}) {
		t.Errorf("inbox = %v", got)
	}
}

// OlderMailTests.aSearchOfARenumberedFolderFindsWhatTheOldNumbersHide
func TestASearchOfARenumberedFolderFindsWhatTheOldNumbersHide(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first := h.imap.Deliver(mail("goes away"), "INBOX")
	h.imap.Deliver(mail("stays"), "INBOX")
	s := h.synced()
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{first}, true))
	must(t, side.Expunge(ctx(), []uint32{first}))
	side.Logout(ctx())
	h.imap.Deliver(mail("zebra"), "INBOX")
	// "stays" is now uid 1 and "zebra" uid 2, the number "stays" had here.
	h.imap.Renumber("INBOX", 9_999)
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 5)
	must(t, err)
	var got []string
	for _, id := range found {
		r, err := h.store.Message(ctx(), id)
		must(t, err)
		got = append(got, r.Subject)
	}
	if !slices.Equal(got, []string{"zebra"}) {
		t.Errorf("found %v", got)
	}
}

// OlderMailTests.laterSyncsKeepTheOlderMail
func TestLaterSyncsKeepTheOlderMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "old", date: daysAgo(150)}.bytes(), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	h.older(s, inbox)
	must(t, s.SyncFolder(ctx(), inbox))
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"old"}) {
		t.Errorf("inbox = %v", got)
	}
}
