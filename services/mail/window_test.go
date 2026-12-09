// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The sync window is the owner's (store.SettingSyncWindowDays): a wider one brings in older mail
// at the next sync, over IMAP and over Graph; a narrower one lets go of nothing held.

func TestTheOwnersWindowIsWhatAnIMAPSyncBringsIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "recent", date: daysAgo(1)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "older", date: daysAgo(100)}.bytes(), "INBOX")
	s := h.synced()
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("the default window: %v", got)
	}
	must(t, h.store.SetSyncWindowDays(ctx(), 120))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"older", "recent"}) {
		t.Fatalf("a 120-day window: %v", got)
	}
	must(t, h.store.SetSyncWindowDays(ctx(), 30))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"older", "recent"}) {
		t.Fatalf("a narrower window let go of %v", got)
	}
}

func TestTheOwnersWindowIsWhatAGraphSyncBringsIn(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Recent", daysAgo(1)))
	g.graph.PutMail(g.folders["inbox"], g.message("Older", daysAgo(100)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Recent"}) {
		t.Fatalf("the default window: %v", got)
	}
	must(t, g.store.SetSyncWindowDays(ctx(), 120))
	g.sync(s, model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Older", "Recent"}) {
		t.Fatalf("a 120-day window: %v", got)
	}
	must(t, g.store.SetSyncWindowDays(ctx(), 30))
	g.sync(s, model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Older", "Recent"}) {
		t.Fatalf("a narrower window let go of %v", got)
	}
}

// A wider window whose new delta's first page fails is still wider at the next sync.
func TestAWiderGraphWindowWhoseFirstPageFailsIsTakenAtTheNextSync(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Recent", daysAgo(1)))
	g.graph.PutMail(g.folders["inbox"], g.message("Older", daysAgo(100)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	must(t, g.store.SetSyncWindowDays(ctx(), 120))
	g.graph.FailNextFreshDelta(500)
	if err := s.SyncFolder(ctx(), g.folder(model.FolderInbox).ID); err == nil {
		t.Fatal("the failed page answered success")
	}
	g.sync(s, model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Older", "Recent"}) {
		t.Fatalf("after the failed page: %v", got)
	}
}

// Mail removed on Graph before a wider window's new delta is gone after it, as the old delta's
// last round says.
func TestMailRemovedBeforeAWiderGraphWindowGoes(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	gone := g.graph.PutMail(g.folders["inbox"], g.message("Gone", daysAgo(1)))
	g.graph.PutMail(g.folders["inbox"], g.message("Stays", daysAgo(2)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	g.graph.RemoveMail(gone)
	must(t, g.store.SetSyncWindowDays(ctx(), 120))
	g.sync(s, model.FolderInbox)
	if got := sortedSubjects(g.rows(model.FolderInbox)); !slices.Equal(got, []string{"Stays"}) {
		t.Fatalf("after the wider window: %v", got)
	}
}

// One mail held in two folders (Gmail's labels and All Mail) is fetched once, its body kept for
// both, counted for both, and the copy whose list facts it changed told.
func TestAMailInTwoFoldersIsFetchedOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: labelled\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nSee the file.\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=plan.pdf\r\n\r\n%PDF\r\n--b--\r\n")
	raw = beyondSample(raw)
	h.imap.Deliver(raw, "INBOX")
	must(t, h.syncer().SyncFolders(ctx()))
	var told []Change
	var mu sync.Mutex
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Changes: func(c Change) { mu.Lock(); told = append(told, c); mu.Unlock() }})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	row := h.rows(model.FolderInbox)[0]
	h.setEmailID(row, "gm:7")
	twin, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderTrash).ID, []model.MessageRow{{
		UID: 9, Thread: row.Thread, From: row.From, Subject: row.Subject, Date: row.Date, InboxClass: model.InboxFocused,
		EmailID: "gm:7",
	}})
	must(t, err)
	mu.Lock()
	told = nil
	mu.Unlock()
	k, err := s.TakeBody(ctx(), row.ID)
	must(t, err)
	if !h.hasBody(twin[0]) || k.bytes != 2*len(raw) || !slices.Equal(k.ids, []model.MessageID{row.ID, twin[0]}) {
		t.Fatalf("kept %+v; the twin has a body: %v", k, h.hasBody(twin[0]))
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(told, func(c Change) bool { return slices.Contains(c.Changed, twin[0]) }) {
		t.Errorf("the twin's new paperclip was not told: %+v", told)
	}
}
