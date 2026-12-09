// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
	"github.com/outwright/outwright-engine/store"
)

// What the commands read through the coordinator: accounts, folders, messages, threads, lists and
// searches by an account's or a folder's name.

func TestTheAccountsAndFoldersAreReadAndAnUnknownOneRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	list, err := c.Accounts(ctx())
	must(t, err)
	if len(list) != 1 || list[0].ID != h.account.ID {
		t.Fatalf("accounts %+v", list)
	}
	folders, err := c.Folders(ctx(), h.account.ID)
	must(t, err)
	if !slices.ContainsFunc(folders, func(f model.Folder) bool { return f.Kind == model.FolderInbox }) {
		t.Fatalf("folders %+v", folders)
	}
	if _, err := c.Folders(ctx(), "nobody"); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("an unknown account's folders: %v", err)
	}
	inbox := h.folder(model.FolderInbox)
	if f, err := c.Folder(ctx(), inbox.ID); err != nil || f.Path != "INBOX" {
		t.Errorf("the Inbox %+v, %v", f, err)
	}
	if _, err := c.Folder(ctx(), 99999); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder: %v", err)
	}
	if err := c.Check(ctx(), "nobody"); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("an unknown account checked: %v", err)
	}
}

// The sync state is what was last told, with the changes still waiting for the server.
func TestTheSyncStateCountsTheChangesWaiting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, _ := h.coordinator()
	if state, pending, err := c.SyncState(ctx(), h.account.ID); err != nil || state != "" || pending != 0 {
		t.Fatalf("before anything: %q %d %v", state, pending, err)
	}
	c.RefreshAll(ctx())
	h.enqueue(model.SetRead(h.rows(model.FolderInbox)[0].ID, true))
	state, pending, err := c.SyncState(ctx(), h.account.ID)
	must(t, err)
	if state == "" || pending != 1 {
		t.Fatalf("after a refresh and a change: %q %d", state, pending)
	}
}

// A thread is read oldest first; ThreadRows keeps only those in the folder asked for; List gives
// each thread one row named by its first message, and with Threads only those threads.
func TestAThreadIsListedOnceAndReadWhole(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Plans", id: "p1@example.org", date: daysAgo(3)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p2@example.org", inReplyTo: "p1@example.org", date: daysAgo(2)}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p3@example.org", inReplyTo: "p1@example.org", date: daysAgo(1)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Other", id: "o1@example.org", date: daysAgo(1)}.bytes(), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	inbox, sent := h.folder(model.FolderInbox), h.folder(model.FolderSent)
	var first, other model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		switch r.MessageIDHeader {
		case "p1@example.org":
			first = r.ID
		case "o1@example.org":
			other = r.ID
		}
	}
	thread, err := c.ThreadOf(ctx(), first)
	must(t, err)
	if len(thread) != 3 || thread[0].ID != first {
		t.Fatalf("thread %v", subjects(thread))
	}
	row, err := c.Message(ctx(), thread[2].ID)
	must(t, err)
	head, err := c.ThreadFirst(ctx(), row)
	must(t, err)
	if !slices.ContainsFunc(thread, func(r model.MessageRow) bool { return r.ID == head }) {
		t.Fatalf("the thread's first %d is not of it", head)
	}
	otherRow, err := c.Message(ctx(), other)
	must(t, err)
	otherHead, err := c.ThreadFirst(ctx(), otherRow)
	must(t, err)
	inInbox, err := c.ThreadRows(ctx(), head, inbox.ID)
	must(t, err)
	if len(inInbox) != 2 || slices.ContainsFunc(inInbox, func(r model.MessageRow) bool { return r.Folder == sent.ID }) {
		t.Fatalf("in the Inbox %+v", inInbox)
	}
	if _, err := c.ThreadRows(ctx(), 99999, 0); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such thread: %v", err)
	}
	if _, err := c.Message(ctx(), 99999); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such message: %v", err)
	}

	listed, err := c.List(ctx(), List{Folder: inbox.ID}, Page{}, 10)
	must(t, err)
	threads := map[model.MessageID]int{}
	for _, l := range listed {
		threads[l.Thread]++
	}
	if len(listed) != 2 || threads[head] != 1 || threads[otherHead] != 1 {
		t.Fatalf("listed %+v", listed)
	}
	only, err := c.List(ctx(), List{Folder: inbox.ID, Threads: []model.MessageID{head, first, 99999}}, Page{}, 10)
	must(t, err)
	if len(only) != 1 || only[0].Thread != head {
		t.Fatalf("only the thread asked: %+v", only)
	}
	if none, err := c.List(ctx(), List{Threads: []model.MessageID{99999}}, Page{}, 10); err != nil || len(none) != 0 {
		t.Fatalf("a thread no message names: %+v, %v", none, err)
	}
	if _, err := c.List(ctx(), List{Folder: 99999}, Page{}, 10); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder listed: %v", err)
	}
	all, err := c.List(ctx(), List{}, Page{}, 10)
	must(t, err)
	if len(all) != 2 {
		t.Errorf("every Inbox lists %d", len(all))
	}
}

// The class of a list is kept only while Focused is on, as the search's is.
func TestAListsClassIsKeptOnlyWhileFocusedIsOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "from bo"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "news", from: "shop@example.org", list: true}.bytes(), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	other := func() int {
		t.Helper()
		l, err := c.List(ctx(), List{Class: model.InboxOther}, Page{}, 10)
		must(t, err)
		return len(l)
	}
	if n := other(); n != 1 {
		t.Fatalf("Other with Focused on: %d", n)
	}
	if n, err := c.UnreadCount(ctx()); err != nil || n != 1 {
		t.Fatalf("the badge with Focused on: %d, %v", n, err)
	}
	must(t, h.store.SetFocused(ctx(), false))
	if n := other(); n != 2 {
		t.Fatalf("Other with Focused off: %d", n)
	}
	if n, err := c.UnreadCount(ctx()); err != nil || n != 2 {
		t.Fatalf("the badge with Focused off: %d, %v", n, err)
	}
}

// A search's folder: is also a folder's id as answers give it, and its path as the owner reads
// it, letters outside ASCII decoded (#194, #195).
func TestASearchNamesAFolderByItsIDAndItsShownPath(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Its mail kept without its body (fetching ahead off), so search finds it by what is stored.
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	h.imap.AddFolder("Ekonomi", "")
	h.imap.AddFolder("Ekonomi/&ANY-vrigt", "")
	h.imap.Deliver(msg{subject: "inbox mail"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "other mail"}.bytes(), "Ekonomi/&ANY-vrigt")
	h.keepUpToDate("Ekonomi/&ANY-vrigt")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	var id model.FolderID
	for _, f := range folders {
		if f.Path == "Ekonomi/&ANY-vrigt" {
			id = f.ID
		}
	}
	if id == 0 {
		t.Fatalf("no folder Ekonomi/Övrigt among %v", folders)
	}
	for _, name := range []string{id.Wire(), strings.ToUpper(id.Wire()), "Ekonomi/Övrigt", "ekonomi/övrigt"} {
		q, err := ParseQuery(`folder:"` + name + `"`)
		must(t, err)
		found, err := c.Find(ctx(), q, Page{}, 10)
		if got := subjectsFound(found); err != nil || !slices.Equal(got, []string{"other mail"}) {
			t.Errorf("the folder as %q: %v, %v", name, got, err)
		}
	}
	for _, q := range []Query{{Folder: "f999999"}, {Folder: id.Wire(), Account: "nobody-else"}} {
		if _, err := c.Find(ctx(), q, Page{}, 10); err == nil {
			t.Errorf("%+v: no fault", q)
		}
	}
	// Words with no folder search every folder, not the Inboxes alone (#193).
	found, err := c.Find(ctx(), Query{Text: "mail"}, Page{}, 10)
	if got := subjectsFound(found); err != nil || len(got) != 2 {
		t.Errorf("words in every folder: %v, %v", got, err)
	}
}

// A search's account: and folder: name an account by its id, address or name, and a folder by
// its kind, name or path; a name that matches nothing is refused.
func TestASearchNamesItsAccountAndFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(msg{subject: "inbox mail"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "work mail"}.bytes(), "Work")
	h.imap.Deliver(msg{subject: "sent mail"}.bytes(), "Sent")
	h.keepUpToDate("Work")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	find := func(q Query) ([]string, error) {
		t.Helper()
		found, err := c.Find(ctx(), q, Page{}, 10)
		return subjectsFound(found), err
	}
	for _, name := range []string{string(h.account.ID), strings.ToUpper(imapserver.User), "example"} {
		got, err := find(Query{Account: name, Folder: "inbox"})
		if err != nil || !slices.Equal(got, []string{"inbox mail"}) {
			t.Errorf("account %q in the Inbox: %v, %v", name, got, err)
		}
	}
	if got, err := find(Query{Folder: "work"}); err != nil || !slices.Equal(got, []string{"work mail"}) {
		t.Errorf("the folder by its name: %v, %v", got, err)
	}
	if got, err := find(Query{Folder: "sent"}); err != nil || !slices.Equal(got, []string{"sent mail"}) {
		t.Errorf("the folder by its kind: %v, %v", got, err)
	}
	if _, err := find(Query{Account: "nobody@example.org"}); !errors.Is(err, ErrUnknownAccount) {
		t.Errorf("an unknown account: %v", err)
	}
	if _, err := find(Query{Folder: "Nowhere"}); !errors.Is(err, ErrUnknownFolder) {
		t.Errorf("an unknown folder: %v", err)
	}
	after, before := daysAgo(2), daysAgo(0)
	if got, err := find(Query{After: &after, Before: &before, Account: imapserver.User}); err != nil || len(got) != 3 {
		t.Errorf("between two days: %v, %v", got, err)
	}
	if got, err := find(Query{Class: model.InboxFocused}); err != nil || len(got) == 0 {
		t.Errorf("Focused: %v, %v", got, err)
	}
}

// A favourite is kept on the folder; marking all read marks every unread message of the folder,
// or of every Inbox, through the queue.
func TestMarkAllReadMarksTheFolderThroughTheQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	h.imap.Deliver(mail("c"), "Work", `\Seen`)
	h.imap.Deliver(mail("d"), "Work")
	h.keepUpToDate("Work")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	work := h.folderAt("Work")
	fav, err := c.SetFavorite(ctx(), work.ID, true)
	must(t, err)
	if !fav.IsFavorite {
		t.Fatal("not a favourite")
	}
	if _, err := c.SetFavorite(ctx(), 99999, true); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder made a favourite: %v", err)
	}
	if n, err := c.MarkAllRead(ctx(), work.ID); err != nil || n != 1 {
		t.Fatalf("marked in Work %d, %v", n, err)
	}
	if n, err := c.MarkAllRead(ctx(), 0); err != nil || n != 2 {
		t.Fatalf("marked in the Inbox %d, %v", n, err)
	}
	if n, err := c.MarkAllRead(ctx(), 0); err != nil || n != 0 {
		t.Fatalf("marked again %d, %v", n, err)
	}
	if _, err := c.MarkAllRead(ctx(), 99999); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder marked: %v", err)
	}
	c.RefreshAll(ctx())
	for _, path := range []string{"INBOX", "Work"} {
		for _, m := range h.imap.Messages(path) {
			if !slices.Contains(m.Flags, `\Seen`) {
				t.Errorf("%s: a message unread on the server", path)
			}
		}
	}
	if ScopeOf(0) != AllInboxes() || ScopeOf(work.ID) != InFolder(work.ID) {
		t.Error("a list's scope")
	}
}

// Sorting a sender's mail moves what is held of it and tells the lists of each message moved.
func TestSettingASendersFocusMovesTheirMailHeld(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "news 1", from: "shop@example.org", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "news 2", from: "shop@example.org", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "from bo"}.bytes(), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	n, err := c.SetFocus(ctx(), "shop@example.org", model.InboxFocused)
	must(t, err)
	if n != 2 || len(r.changed(h.folder(model.FolderInbox).ID)) != 2 {
		t.Fatalf("moved %d, told %v", n, r.mailEvents())
	}
	for _, row := range h.rows(model.FolderInbox) {
		if row.InboxClass != model.InboxFocused {
			t.Errorf("%q is %s", row.Subject, row.InboxClass)
		}
	}
	// Sorted again, the answer is still the sender's mail held, every message of it there.
	if n, err := c.SetFocus(ctx(), "shop@example.org", model.InboxFocused); err != nil || n != 2 {
		t.Errorf("sorted again %d, %v", n, err)
	}
}

// Words held complete the last word typed.
func TestSuggestedWordsCompleteTheLastWord(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Its mail kept without its body (fetching ahead off), so search finds it by what is stored.
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	h.imap.Deliver(msg{subject: "Quarterly planning", body: "planning the quarter"}.bytes(), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	words, err := c.SuggestedWords(ctx(), "budget pla", 5)
	must(t, err)
	if !slices.Contains(words, "planning") {
		t.Fatalf("suggested %v", words)
	}
}

// An attachment is read by its index as Open lists it; an index out of range is no part.
func TestAnAttachmentIsReadByItsIndex(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Report", "Date: Thu, 05 Nov 2026 12:00:00 +0000",
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "See attached.",
		"--b1", `Content-Type: text/csv; name="report.csv"`, `Content-Disposition: attachment; filename="report.csv"`, "",
		"a,b", "1,2",
		"--b1--", "",
	}, "\r\n")
	h.imap.Deliver([]byte(raw), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	id := h.rows(model.FolderInbox)[0].ID
	part, data, err := c.Attachment(ctx(), id, 0)
	must(t, err)
	if part.Name != "report.csv" || !strings.HasPrefix(part.Type, "text/csv") || part.Size != len(data) ||
		!strings.Contains(string(data), "1,2") {
		t.Fatalf("part %+v, %q", part, data)
	}
	for _, index := range []int{-1, 1} {
		if _, _, err := c.Attachment(ctx(), id, index); !errors.Is(err, ErrNoSuchPart) {
			t.Errorf("index %d: %v", index, err)
		}
	}
	if _, _, err := c.Attachment(ctx(), 99999, 0); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such message: %v", err)
	}
}

// The IMAP server's ID is asked of the account's syncer; an account not synced here is unknown.
func TestTheServersIDIsAskedOfItsAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Identify(map[string]string{"name": "Fake", "version": "1.0"})
	c, _ := h.coordinator()
	if _, err := c.ServerID(ctx(), h.account.ID); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("before any syncer: %v", err)
	}
	c.RefreshAll(ctx())
	fields, err := c.ServerID(ctx(), h.account.ID)
	must(t, err)
	if fields["name"] != "Fake" || fields["version"] != "1.0" {
		t.Fatalf("fields %v", fields)
	}
}

// The messages a server search brought in are let go of once the search is done; ids no message
// has are passed over.
func TestForgetFoundLetsGoOfWhatTheSearchBrought(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	gone, err := c.ForgetFound(ctx(), []model.MessageID{99999})
	if err != nil || len(gone) != 0 {
		t.Fatalf("nothing to forget: %v, %v", gone, err)
	}
}

// What is waiting for the server is listed by account; a retry forgets the failures and runs the
// queue; only a send can be taken out, its draft staying in Drafts.
func TestTheChangesWaitingAreListedRetriedAndASendDiscarded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	draft := h.draft(0)
	sendID, err := h.store.Enqueue(ctx(), model.Send(draft))
	must(t, err)
	readID, err := h.store.Enqueue(ctx(), model.SetRead(h.rows(model.FolderInbox)[0].ID, true))
	must(t, err)
	_, err = h.store.Fail(ctx(), readID, "refused")
	must(t, err)

	all, err := c.Pending(ctx(), "")
	must(t, err)
	mine, err := c.Pending(ctx(), h.account.ID)
	must(t, err)
	if len(all) != 2 || len(mine) != 2 || all[1].ID != readID || all[1].Attempts != 1 || all[1].Code != "refused" {
		t.Fatalf("waiting %+v / %+v", all, mine)
	}
	if _, err := c.Pending(ctx(), "nobody"); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("an unknown account's changes: %v", err)
	}

	if err := c.DiscardSend(ctx(), readID); !errors.Is(err, ErrNotASend) {
		t.Errorf("a change discarded: %v", err)
	}
	if err := c.DiscardSend(ctx(), 99999); !errors.Is(err, ErrNoSuchChange) {
		t.Errorf("no such send discarded: %v", err)
	}
	if err := c.RetryPending(ctx(), 99999); !errors.Is(err, ErrNoSuchChange) {
		t.Errorf("no such change retried: %v", err)
	}
	must(t, c.RetryPending(ctx(), readID))
	if p, err := h.store.PendingAction(ctx(), readID); err == nil && p.Attempts != 0 {
		t.Errorf("the failures kept: %+v", p)
	}

	before := len(r.mailEvents())
	must(t, c.DiscardSend(ctx(), sendID))
	if _, err := h.store.PendingAction(ctx(), sendID); !errors.Is(err, store.ErrNoSuchAction) {
		t.Fatalf("the send still queued: %v", err)
	}
	if row, ok := h.message(draft); !ok || row.Folder != h.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft %+v, %v", row, ok)
	}
	if got := r.mailEvents()[before:]; !slices.ContainsFunc(got, func(e mailEvent) bool { return slices.Contains(e.changed, draft) }) {
		t.Errorf("the draft not told changed: %+v", got)
	}
	c.RefreshAll(ctx())
	if n := len(h.smtp.Received()); n != 0 {
		t.Errorf("a discarded send went: %d", n)
	}
}

// The people the owner knows are those mail went to and came from, the most messages first, then
// the contacts' addresses; never the owner's own, one per address, a contact's name filling a
// missing one, at most the limit.
func TestThePeopleAreCorrespondentsThenContacts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "1", from: "bo@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "2", from: "Bo <BO@example.org>"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "3", from: "ann@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "3b", from: "ann@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "4", from: imapserver.User, to: "ann@example.org, " + imapserver.User}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "5", from: "cy@example.org"}.bytes(), "INBOX")
	h.account.CardDAV = "http://127.0.0.1:1/"
	must(t, h.store.SaveAccount(ctx(), h.account))
	must(t, h.store.ReplaceAddressBooks(ctx(), h.account.ID, []store.BookListing{{Href: "/books/work/", Name: "Work"}}))
	books, err := h.store.AddressBooks(ctx(), h.account.ID)
	must(t, err)
	for _, d := range []model.ContactDetails{
		{GivenName: "Cy", FamilyName: "Dahl", Emails: []model.Labeled{{Value: "cy@example.org"}}},
		{GivenName: "Di", Emails: []model.Labeled{{Value: "di@example.org"}, {Value: imapserver.User}}},
		{Emails: []model.Labeled{{Value: "ed@example.org"}}},
	} {
		_, err := h.store.CreateContact(ctx(), d, nil, books[0].ID)
		must(t, err)
	}
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	people, err := c.People(ctx(), 10)
	must(t, err)
	var emails []string
	names := map[string]string{}
	for _, p := range people {
		emails = append(emails, strings.ToLower(p.Email))
		names[strings.ToLower(p.Email)] = p.Name
	}
	want := []string{"ann@example.org", "bo@example.org", "cy@example.org", "di@example.org", "ed@example.org"}
	if !slices.Equal(emails, want) {
		t.Fatalf("people %v", emails)
	}
	if names["bo@example.org"] != "Bo" || names["cy@example.org"] != "Cy Dahl" || names["ed@example.org"] != "" {
		t.Errorf("names %v", names)
	}
	two, err := c.People(ctx(), 2)
	must(t, err)
	if len(two) != 2 {
		t.Errorf("limit 2 gave %d", len(two))
	}
}

// A reply to a protected message quotes it as the build's protections open it: the opened text,
// and the original said decrypted. Without a protection that opens it, nothing is quoted.
func TestAReplyToAProtectedMessageQuotesItOpened(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	fake := newFake(t)
	ps := protections(fake)
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	d, err := c.Compose(ctx(), writing.Request{Kind: writing.KindReply, From: id, Text: "Thanks"}, 0)
	must(t, err)
	if !d.Quoted || d.Start.Original != writing.OriginalDecrypted || !strings.Contains(d.Start.QuoteText, "Quarterly numbers") {
		t.Fatalf("opened: quoted %v, original %q", d.Quoted, d.Start.Original)
	}
	plain, _ := h.coordinator()
	d, err = plain.Compose(ctx(), writing.Request{Kind: writing.KindReply, From: id, Text: "Thanks"}, 0)
	must(t, err)
	if d.Quoted {
		t.Fatal("a message no protection opens is quoted")
	}
}

// People with as many messages are ordered by address, case ignored as everywhere else in the
// list: one written in capitals does not go first for it.
func TestPeopleTiedByCountAreOrderedByAddressCaseIgnored(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "1", from: "Bo <BO@example.org>"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "2", from: "ann@example.org"}.bytes(), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	people, err := c.People(ctx(), 10)
	must(t, err)
	var emails []string
	for _, p := range people {
		emails = append(emails, strings.ToLower(p.Email))
	}
	if !slices.Equal(emails, []string{"ann@example.org", "bo@example.org"}) {
		t.Errorf("people %v", emails)
	}
}

// A reply to a reply that syncs in the same batch as the first message, while the reply between
// them waits in another folder, reads as one thread with both.
func TestAReplyToAReplyJoinsItsThreadAcrossFolders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Plans", id: "p1@example.org", date: daysAgo(3)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p2@example.org", inReplyTo: "p1@example.org", date: daysAgo(2)}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p3@example.org", inReplyTo: "p2@example.org", date: daysAgo(1)}.bytes(), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	var first model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.MessageIDHeader == "p1@example.org" {
			first = r.ID
		}
	}
	thread, err := c.ThreadOf(ctx(), first)
	must(t, err)
	if len(thread) != 3 {
		t.Fatalf("thread %v", subjects(thread))
	}
}

// withAttachment is a message of text and a PDF of size bytes (base64 in lines), wrapped in
// multipart/signed when signed; inline: its text is an inline PGP signed message.
func withAttachment(subject, text string, size int, signed bool) []byte {
	pdf := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("%PDF-1.4 synthetic "), size/19+1)[:size])
	var lines []string
	for len(pdf) > 76 {
		lines, pdf = append(lines, pdf[:76]), pdf[76:]
	}
	encoded := strings.Join(append(lines, pdf), "\r\n")
	mixed := "Content-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n" +
		"--b1\r\nContent-Type: application/pdf; name=\"minutes.pdf\"\r\nContent-Disposition: attachment; filename=\"minutes.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + encoded + "\r\n--b1--\r\n"
	head := "From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: " +
		daysAgo(1).Format("Mon, 02 Jan 2006 15:04:05 -0700") + "\r\nMIME-Version: 1.0\r\n"
	if !signed {
		return []byte(head + mixed)
	}
	return []byte(head + "Content-Type: multipart/signed; protocol=\"application/pgp-signature\"; micalg=pgp-sha256; boundary=\"s1\"\r\n\r\n" +
		"--s1\r\n" + mixed + "--s1\r\nContent-Type: application/pgp-signature\r\n\r\n-----BEGIN PGP SIGNATURE-----\r\nAAAA\r\n" +
		"-----END PGP SIGNATURE-----\r\n--s1--\r\n")
}

// opened is c's Open of id, which must answer within a few seconds.
func openedSoon(t *testing.T, c *Coordinator, id model.MessageID) Opened {
	t.Helper()
	type result struct {
		o   Opened
		err error
	}
	done := make(chan result, 1)
	go func() {
		o, err := c.Open(ctx(), id)
		done <- result{o, err}
	}()
	r := wait.Recv(t, "the open, which waited for the whole message", done)
	must(t, r.err)
	return r.o
}

// waitingOnTheSet waits until a fetch of the account waits for a body another fetch has on its
// way (held at the server), rather than asking for it a second time.
func waitingOnTheSet(t *testing.T, c *Coordinator, account model.AccountID) {
	t.Helper()
	wait.Until(t, "the fetch to wait for the body on its way", func() bool {
		ms, ok := c.Syncer(account)
		if !ok {
			return false
		}
		s := ms.(*Syncer)
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.awaiting > 0
	})
}

// wholeFetches counts the FETCHes of whole bodies the server was sent.
func wholeFetches(served []string) int {
	n := 0
	for _, c := range served {
		up := strings.ToUpper(c)
		if strings.Contains(up, " FETCH ") && (strings.Contains(up, "BODY.PEEK[]") || strings.Contains(up, "BODY[]")) {
			n++
		}
	}
	return n
}

// A message not held, with a large attachment, opens with its text while the attachment is still
// on its way: the text and the attachment list come first, the whole message after.
func TestOpenShowsTextBeforeAttachments(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(withAttachment("Minutes", "The minutes are attached.", 5<<20, false), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldBodies()
	defer h.imap.ReleaseBodies()
	o := openedSoon(t, c, id)
	if strings.TrimSpace(o.Text) != "The minutes are attached." {
		t.Errorf("text %q", o.Text)
	}
	if !slices.ContainsFunc(o.Parts, func(p Part) bool { return p.Name == "minutes.pdf" && p.Type == "application/pdf" }) {
		t.Errorf("attachments %+v", o.Parts)
	}
	if !o.FromParts {
		t.Error("not said to be shown from parts")
	}
	if row, err := h.store.Message(ctx(), id); err != nil || row.HasBody {
		t.Errorf("the body is held before the server sent it: %+v %v", row.HasBody, err)
	}
}

// Once the whole message comes (as background work after the open), it is the body, the server's
// exact bytes, and the parts are let go of.
func TestWholeReplacesParts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := withAttachment("Minutes", "The minutes are attached.", 5<<20, false)
	h.imap.Deliver(raw, "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldBodies()
	openedSoon(t, c, id)
	if parts, err := h.store.Parts(ctx(), id); err != nil || len(parts) == 0 {
		t.Fatalf("no parts held after the open: %v", err)
	}
	h.imap.ReleaseBodies()
	wait.Until(t, "the whole message never came", func() bool { row, err := h.store.Message(ctx(), id); return err == nil && row.HasBody })
	body, err := h.store.Body(ctx(), id)
	must(t, err)
	if !bytes.Equal(body, h.imap.Messages("INBOX")[0].Data) {
		t.Error("the body is not the server's bytes")
	}
	if parts, err := h.store.Parts(ctx(), id); err != nil || len(parts) != 0 {
		t.Errorf("%d parts held beside the body (%v)", len(parts), err)
	}
	o, err := c.Open(ctx(), id)
	must(t, err)
	if o.FromParts || len(o.Parts) != 1 {
		t.Errorf("read from the body: from parts %v, attachments %+v", o.FromParts, o.Parts)
	}
}

// Signed or encrypted mail, by its structure or inline, is never shown from parts: its open fetches
// it whole, and no part of it is held.
func TestOpenProtectedFetchesWhole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"multipart/signed", withAttachment("Signed", "Signed minutes.", 5<<20, true)},
		{"inline", withAttachment("Inline", "-----BEGIN PGP SIGNED MESSAGE-----\r\nHash: SHA256\r\n\r\nSigned minutes.\r\n"+
			"-----BEGIN PGP SIGNATURE-----\r\nAAAA\r\n-----END PGP SIGNATURE-----", 5<<20, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(tc.raw, "INBOX")
			c, _ := h.coordinator()
			c.RefreshAll(ctx())
			id := h.rows(model.FolderInbox)[0].ID
			h.imap.ForgetServedCommands()
			o, err := c.Open(ctx(), id)
			must(t, err)
			if o.FromParts {
				t.Error("shown from parts")
			}
			if n := wholeFetches(h.imap.ServedCommands()); n != 1 {
				t.Errorf("%d whole fetches", n)
			}
			if row, err := h.store.Message(ctx(), id); err != nil || !row.HasBody {
				t.Errorf("not held whole after its open (%v)", err)
			}
			if parts, err := h.store.Parts(ctx(), id); err != nil || len(parts) != 0 {
				t.Errorf("%d parts held (%v)", len(parts), err)
			}
		})
	}
}

// A conversation's messages not held are fetched in one set.
func TestOpenConversationOneSet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	long := "A longer answer."
	h.imap.Deliver(msg{subject: "Plans", id: "p1@example.org", date: daysAgo(3), body: long}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p2@example.org", inReplyTo: "p1@example.org", date: daysAgo(2), body: long}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p3@example.org", inReplyTo: "p2@example.org", date: daysAgo(1), body: long}.bytes(), "INBOX")
	s := h.synced()
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.HasBody {
			t.Fatalf("message %d held before it was opened", r.ID)
		}
		ids = append(ids, r.ID)
	}
	h.imap.ForgetServedCommands()
	must(t, s.OpenConversation(ctx(), ids))
	if n := wholeFetches(h.imap.ServedCommands()); n != 1 {
		t.Errorf("%d whole fetches for the conversation, want one set", n)
	}
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || !row.HasBody {
			t.Errorf("message %d not held (%v)", id, err)
		}
	}
}

// A small message that came whole with its summary (its text shorter than the sample asked, header
// and text its exact size) is kept as its body at sync, an encrypted one closed: nothing is
// decrypted for a message not opened. One whose size the server gives otherwise is not kept.
func TestASmallMessageIsKeptWholeAtSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	plain := msg{subject: "Small", small: true}.bytes()
	h.imap.Deliver(plain, "INBOX")
	h.imap.Deliver(encryptedMime("Sealed"), "INBOX")
	fake := newFake(t)
	s := h.syncerWith(protections(fake))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	rows := h.rows(model.FolderInbox)
	if len(rows) != 2 || !rows[0].HasBody || !rows[1].HasBody {
		t.Fatalf("small messages not held at sync: %+v", rows)
	}
	body, err := h.store.Body(ctx(), rows[0].ID)
	must(t, err)
	if !bytes.Equal(body, plain) {
		t.Errorf("body %q", body)
	}
	if rows[1].IsDecrypted || rows[1].Subject == "Budget" {
		t.Errorf("an encrypted message was decrypted at sync: %+v", rows[1])
	}

	other := newHarness(t)
	off := msg{subject: "Off", small: true}.bytes()
	other.imap.Deliver(off, "INBOX")
	other.imap.ReportSizesAs(len(off) + 10)
	other.synced()
	if r := other.rows(model.FolderInbox); len(r) != 1 || r[0].HasBody {
		t.Errorf("a message whose size disagrees was kept: %+v", r)
	}
}

// threeInAConversation delivers a conversation of three messages, none held whole after the
// coordinator's sync, and answers the coordinator and the messages, oldest first.
func (h *harness) threeInAConversation() (*Coordinator, []model.MessageID) {
	h.t.Helper()
	long := "A longer answer."
	h.imap.Deliver(msg{subject: "Plans", id: "p1@example.org", date: daysAgo(3), body: long}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p2@example.org", inReplyTo: "p1@example.org", date: daysAgo(2), body: long}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p3@example.org", inReplyTo: "p2@example.org", date: daysAgo(1), body: long}.bytes(), "INBOX")
	c, _ := h.coordinator()
	must(h.t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	rows := h.rows(model.FolderInbox)
	slices.SortFunc(rows, func(a, b model.MessageRow) int { return a.Date.Compare(b.Date) })
	var ids []model.MessageID
	for _, r := range rows {
		if r.HasBody {
			h.t.Fatalf("message %d held before it was opened", r.ID)
		}
		ids = append(ids, r.ID)
	}
	return c, ids
}

// Opening a conversation shows the messages held at once: the set of bodies not held is fetched
// behind them, and a message of it opened meanwhile waits for that set rather than fetching
// itself again.
func TestConversationShowsHeldFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, ids := h.threeInAConversation()
	must(t, c.FetchBody(ctx(), ids[0]))
	rows := make([]model.MessageRow, 0, len(ids))
	for _, id := range ids {
		row, err := h.store.Message(ctx(), id)
		must(t, err)
		rows = append(rows, row)
	}
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	wait.Returns(t, "opening the conversation while the server holds its bodies", func() {
		c.OpenConversation(ctx(), rows)
	})
	wait.Returns(t, "reading the message held", func() {
		o, err := c.Open(ctx(), ids[0])
		must(t, err)
		if !strings.Contains(o.Text, "A longer answer.") {
			t.Errorf("read %q", o.Text)
		}
	})
	wait.Until(t, "the bodies not held were not asked for", func() bool { return wholeFetches(h.imap.ServedCommands()) == 1 })
	opened := make(chan Opened, 1)
	go func() {
		o, err := c.Open(ctx(), ids[2])
		must(t, err)
		opened <- o
	}()
	waitingOnTheSet(t, c, h.account.ID)
	h.imap.ReleaseBodies()
	if o := <-opened; !strings.Contains(o.Text, "A longer answer.") {
		t.Errorf("read %q", o.Text)
	}
	if n := wholeFetches(h.imap.ServedCommands()); n != 1 {
		t.Errorf("%d whole fetches, want the conversation's one set", n)
	}
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || !row.HasBody {
			t.Errorf("message %d not held (%v)", id, err)
		}
	}
}

// The message the owner opens is fetched next: when its body is on its way already (fetched in
// the background behind its parts), the owner's fetch takes that one rather than a second.
func TestSelectedMessageFetchedNext(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, ids := h.threeInAConversation()
	row, err := h.store.Message(ctx(), ids[2])
	must(t, err)
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	c.wholeSoon(ctx(), row)
	wait.Until(t, "the body behind the parts was not asked for", func() bool { return wholeFetches(h.imap.ServedCommands()) == 1 })
	fetched := make(chan error, 1)
	go func() { fetched <- c.FetchBody(ctx(), row.ID) }()
	waitingOnTheSet(t, c, h.account.ID)
	h.imap.ReleaseBodies()
	must(t, <-fetched)
	if n := wholeFetches(h.imap.ServedCommands()); n != 1 {
		t.Errorf("%d whole fetches of one message", n)
	}
	if got, err := h.store.Message(ctx(), row.ID); err != nil || !got.HasBody {
		t.Errorf("not held (%v)", err)
	}
}

// SyncState is the account's sync state as last told (protocol.md's sync states) and how many
// of its changes wait to reach its server; state is "" before anything was told.
func (c *Coordinator) SyncState(ctx context.Context, id model.AccountID) (state string, pending int, err error) {
	pending, err = c.cfg.Store.PendingCount(ctx, id)
	if err != nil {
		return "", 0, storeErr(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.told[id].state, pending, nil
}

// sameFiles fails the test unless every file mail.files lists for id (Files) is the one
// mail.attachment answers at its index, and Open lists them at the same indexes.
func sameFiles(t *testing.T, c *Coordinator, id model.MessageID) []Part {
	t.Helper()
	row, err := c.cfg.Store.Message(ctx(), id)
	must(t, err)
	files, err := c.Files(ctx(), row)
	must(t, err)
	if len(files) == 0 {
		t.Fatal("no files listed")
	}
	for i, f := range files {
		part, data, err := c.Attachment(ctx(), id, i)
		if err != nil {
			t.Errorf("file %d (%s): %v", i, f.Name, err)
			continue
		}
		// A part its sync listed with no name is named as reading it names one.
		if f.Name != "" && part.Name != f.Name || part.Type != f.Type || part.Size != len(data) {
			t.Errorf("file %d is %s (%s) in the list, %s (%s) fetched", i, f.Name, f.Type, part.Name, part.Type)
		}
	}
	o, err := c.Open(ctx(), id)
	must(t, err)
	for i, f := range files {
		if i >= len(o.Parts) || o.Parts[i].Type != f.Type || f.Name != "" && o.Parts[i].Name != f.Name {
			t.Errorf("file %d is %s in the list, not at that index when opened: %+v", i, f.Name, o.Parts)
		}
	}
	return files
}

// A message whose structure lists a part the body's reading does not show as a file (a signature
// of a signed part inside it) before a real file numbers its files one way for mail.files and
// mail.attachment.
func TestFilesAndAttachmentNumberAroundAPartNotShown(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Forwarded", "Date: Thu, 05 Nov 2026 12:00:00 +0000",
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "See below.",
		"--b1", `Content-Type: multipart/signed; protocol="application/pgp-signature"; micalg=pgp-sha256; boundary="s1"`, "",
		"--s1", "Content-Type: text/plain; charset=utf-8", "", "Signed words.",
		"--s1", "Content-Type: application/pgp-signature", "", "-----BEGIN PGP SIGNATURE-----", "AAAA", "-----END PGP SIGNATURE-----",
		"--s1--",
		"--b1", `Content-Type: text/csv; name="report.csv"`, `Content-Disposition: attachment; filename="report.csv"`, "",
		"a,b", "1,2",
		"--b1--", "",
	}, "\r\n")
	h.imap.Deliver([]byte(raw), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	id := h.rows(model.FolderInbox)[0].ID
	// As a sync kept the list before it left signatures out.
	must(t, h.store.SetAttachments(ctx(), id, []store.Attachment{
		{Section: "2.2", Type: "application/pgp-signature", Size: 40},
		{Section: "3", Type: "text/csv", Name: "report.csv", Size: 8},
	}))
	files := sameFiles(t, c, id)
	if len(files) < 2 || files[1].Name != "report.csv" {
		t.Errorf("the file is not listed after the signature: %+v", files)
	}
}

// A signed message a protection opens (not encrypted) numbers its files one way for mail.files
// and mail.attachment, though what the protection shows differs from its structure.
func TestFilesAndAttachmentNumberASignedMessageAlike(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(withAttachment("Minutes", "Signed minutes.", 2000, true), "INBOX")
	h.synced()
	p := newFake(t)
	p.handlesAny = true
	p.facts = &model.ProtectionFacts{Decryption: model.NotEncrypted}
	p.inner = innerMessage(t, "Minutes", "Signed minutes.", []mime.Attachment{
		{Filename: "inner.bin", MIMEType: "application/octet-stream", Data: []byte("inner bytes")},
	})
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = protections(p) })
	files := sameFiles(t, c, h.rows(model.FolderInbox)[0].ID)
	if files[0].Name != "minutes.pdf" {
		t.Errorf("the signed file is not the first listed: %+v", files)
	}
	if slices.ContainsFunc(files, func(p Part) bool { return p.Type == "application/pgp-signature" }) {
		t.Errorf("the signature is listed as a file: %+v", files)
	}
}

// #232: a file a sync kept without its name (a server's structure gave it only as RFC 2231, which
// an earlier sync did not read) takes the name the body gives once the message is read whole.
func TestAFileKeptWithoutItsNameIsNamedWhenReadWhole(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := strings.Join([]string{
		"From: bo@example.org", "To: jk@example.org", "Subject: Yearbook", "Date: Thu, 05 Nov 2026 12:00:00 +0000",
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "The yearbook.",
		"--b1", "Content-Type: application/pdf", "Content-Disposition: attachment; filename*=utf-8''%C3%A5rsbok.pdf", "",
		"%PDF-1.4",
		"--b1", "Content-Type: image/png", "Content-ID: <logo@example.org>", "Content-Disposition: inline", "", "PNG",
		"--b1--", "",
	}, "\r\n")
	h.imap.Deliver([]byte(raw), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	id := h.rows(model.FolderInbox)[0].ID
	// As an earlier sync kept the list.
	must(t, h.store.SetAttachments(ctx(), id, []store.Attachment{{Section: "2", Type: "application/pdf", Size: 8},
		{Section: "3", Type: "image/png", Size: 3, Inline: true}}))
	_, err := c.Open(ctx(), id)
	must(t, err)
	c.Wait() // the name is kept after the read answers
	kept, err := h.store.Attachments(ctx(), id)
	must(t, err)
	// A part the sender gave no name keeps none: the reader's own word for it is no name of the sender's.
	if len(kept) != 2 || kept[0].Name != "årsbok.pdf" || kept[1].Name != "" {
		t.Errorf("kept %+v", kept)
	}
}

// prefixSeeds are FuzzPrefix's seeds, run as unit cases by TestPrefixSeeds.
func prefixSeeds(_ testing.TB, add func(html string, n int)) {
	add("<p>Hello <b>there</b></p>", 5)
	add("<div style=\"display:none\">hidden</div>ä<", 1)
	add("\xff\xfe<", 0)
}

func TestPrefixSeeds(t *testing.T) {
	t.Parallel()
	prefixSeeds(t, func(html string, n int) { checkPrefix(t, html, n) })
}

func checkPrefix(t *testing.T, html string, n int) {
	cut := prefix(html, max(n, 0))
	if len(cut) > max(n, 0) || !strings.HasPrefix(html, cut) {
		t.Fatalf("prefix %q of %q at %d", cut, html, n)
	}
}
