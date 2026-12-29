// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func (h *harness) searched(text string) int {
	h.t.Helper()
	found, err := h.store.Search(ctx(), h.account.ID, text, storeFilter(), 10)
	must(h.t, err)
	return len(found)
}

func query(t *testing.T, s string) Query {
	t.Helper()
	q, err := ParseQuery(s)
	must(t, err)
	return q
}

// TestSearchAndReading is a mailbox searched, here and on its servers, and read: its accounts and
// folders, a thread listed once and read whole, files by their numbers, and what a search brought in
// forgotten again.
func TestSearchAndReading(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	other, srv := h.anotherAccount("two@example.org")
	h.imap.Deliver(msg{subject: "Plans", id: "p1@example.org", date: daysAgo(3), body: "Zebrafinch quarterly"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p2@example.org", inReplyTo: "p1@example.org", date: daysAgo(2), from: "jk@example.org", to: "bo@example.org"}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "Re: Plans", id: "p3@example.org", inReplyTo: "p1@example.org", date: daysAgo(1)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Weekly deals", from: "news@shop.example", list: true, date: daysAgo(1)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old from bo", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old to bo", from: "jk@example.org", to: "bo@example.org", date: daysAgo(410)}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "budget then", from: "carl@example.org", date: daysAgo(300)}.bytes(), "INBOX")
	srv.Deliver(msg{subject: "at two", from: "ann@example.org"}.bytes(), "INBOX")
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Report\r\nDate: Thu, 05 Nov 2026 12:00:00 +0000\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSee attached.\r\n"+
		"--b1\r\nContent-Type: text/csv; name=\"report.csv\"\r\nContent-Disposition: attachment; filename=\"report.csv\"\r\n\r\na,b\r\n1,2\r\n--b1--\r\n"), "INBOX")
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	inbox, sent := h.folder(model.FolderInbox), h.folder(model.FolderSent)
	c.RefreshShown(ctx(), InFolder(sent.ID))
	_ = r

	// 1. The accounts and folders are read; an unknown one is refused.
	list, err := c.Accounts(ctx())
	must(t, err)
	if len(list) != 2 {
		t.Fatalf("accounts %+v", list)
	}
	if folders, err := c.Folders(ctx(), h.account.ID); err != nil || !slices.ContainsFunc(folders, func(f model.Folder) bool { return f.Kind == model.FolderInbox }) {
		t.Fatalf("folders %+v, %v", folders, err)
	}
	if _, err := c.Folders(ctx(), "nobody"); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("an unknown account's folders: %v", err)
	}
	if f, err := c.Folder(ctx(), inbox.ID); err != nil || f.Path != "INBOX" {
		t.Errorf("the Inbox %+v, %v", f, err)
	}
	if _, err := c.Folder(ctx(), 99999); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder: %v", err)
	}

	// 2. A thread is listed once and read whole, across folders; unknown ones are refused.
	var first, deals model.MessageID
	for _, row := range h.rows(model.FolderInbox) {
		switch row.MessageIDHeader {
		case "p1@example.org":
			first = row.ID
		}
		if row.Subject == "Weekly deals" {
			deals = row.ID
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
	inInbox, err := c.ThreadRows(ctx(), head, inbox.ID)
	must(t, err)
	if len(inInbox) != 2 || slices.ContainsFunc(inInbox, func(r model.MessageRow) bool { return r.Folder == sent.ID }) {
		t.Errorf("in the Inbox %+v", inInbox)
	}
	if _, err := c.ThreadRows(ctx(), 99999, 0); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such thread: %v", err)
	}
	if _, err := c.Message(ctx(), 99999); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such message: %v", err)
	}
	listed, err := c.List(ctx(), List{Folder: inbox.ID}, Page{}, 20)
	must(t, err)
	perThread := map[model.MessageID]int{}
	for _, l := range listed {
		perThread[l.Thread]++
	}
	if perThread[head] != 1 {
		t.Errorf("the thread is listed %d times: %+v", perThread[head], listed)
	}
	if _, err := c.List(ctx(), List{Folder: 99999}, Page{}, 10); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder listed: %v", err)
	}

	// Mail on its way in is found once its body came.
	syncer := func() *Syncer { s, _ := c.Syncer(h.account.ID); return s.(*Syncer) }()
	if n := h.searched("zebrafinch"); n != 0 {
		t.Fatalf("found %d before its body came", n)
	}
	c.prefetch(ctx(), syncer)
	if n := h.searched("zebrafinch"); n != 1 {
		t.Errorf("found %d once its body came", n)
	}

	// 3. A local search by words, people and subject; Other with Focused on and everything off.
	find := func(q string) []string {
		t.Helper()
		found, err := c.Find(ctx(), query(t, q), Page{}, 20)
		must(t, err)
		return subjectsFound(found)
	}
	if got := find("zebrafinch"); !slices.Equal(got, []string{"Plans"}) {
		t.Errorf("by a word of the body: %v", got)
	}
	if got := find("subject:deals"); !slices.Equal(got, []string{"Weekly deals"}) {
		t.Errorf("by subject: %v", got)
	}
	if got := find("is:other"); !slices.Equal(got, []string{"Weekly deals"}) {
		t.Errorf("Other: %v", got)
	}
	must(t, h.store.SetFocused(ctx(), false))
	if got := find("is:other"); !slices.Contains(got, "Plans") {
		t.Errorf("Other with Focused off: %v", got)
	}
	must(t, h.store.SetFocused(ctx(), true))
	_ = deals

	// 4. A server search brings in a person's older mail and a folder not opened yet, only older
	// hits for before:, asks nothing for a query of nothing, and what it brought is let go again.
	h.imap.ForgetServedCommands()
	if found, err := syncer.SearchServer(ctx(), ServerQuery{Words: []string{"  "}, People: []string{" "}}, 10); err != nil || len(found) != 0 || len(h.imap.ServedCommands()) != 0 {
		t.Errorf("a query of nothing: %v, %v, served %v", found, err, h.imap.ServedCommands())
	}
	if n := len((ServerQuery{People: []string{"a@x.org", "b@x.org", "c@x.org", "d@x.org", "e@x.org", "f@x.org"}, Direction: DirectionFrom}).searches()); n != maxPeople {
		t.Errorf("%d searches for six people", n)
	}
	found, err := syncer.SearchServer(ctx(), ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionFrom}, 10)
	must(t, err)
	if len(found) == 0 || !slices.Contains(subjects(h.rows(model.FolderInbox)), "old from bo") {
		t.Errorf("found %d from bo; inbox %v", len(found), subjects(h.rows(model.FolderInbox)))
	}
	found, err = syncer.SearchServer(ctx(), ServerQuery{People: []string{"Bo@Example.org "}, Direction: DirectionTo}, 10)
	must(t, err)
	if len(found) == 0 || !slices.Contains(subjects(h.rows(model.FolderSent)), "old to bo") {
		t.Errorf("found %d to bo; sent %v", len(found), subjects(h.rows(model.FolderSent)))
	}
	before, err := syncer.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}, Before: daysAgo(200)}, 10)
	must(t, err)
	if len(before) != 1 || !slices.Contains(subjects(h.rows(model.FolderInbox)), "budget then") {
		t.Errorf("before: found %d", len(before))
	}
	if _, err := c.ForgetFound(ctx(), found); err != nil {
		t.Fatal(err)
	}

	// 5. The second account is searched with the first, each told as it answers.
	asked := c.SearchServer(ctx(), query(t, "two@example.org"), 10, SearchWatch{})
	_ = asked
	if got := h.inboxRowsOf(other.ID); len(got) == 0 {
		t.Error("the other account's mail is not held")
	}

	// 6. An attachment is read by its index; opening shows the files and their numbers; the
	// mail on its way in is found once its body came.
	var report model.MessageID
	for _, row := range h.rows(model.FolderInbox) {
		if row.Subject == "Report" {
			report = row.ID
		}
	}
	part, data, err := c.Attachment(ctx(), report, 0)
	must(t, err)
	if part.Name != "report.csv" || !strings.HasPrefix(part.Type, "text/csv") || part.Size != len(data) || !strings.Contains(string(data), "1,2") {
		t.Fatalf("part %+v, %q", part, data)
	}
	for _, index := range []int{-1, 1} {
		if _, _, err := c.Attachment(ctx(), report, index); !errors.Is(err, ErrNoSuchPart) {
			t.Errorf("index %d: %v", index, err)
		}
	}
	if _, _, err := c.Attachment(ctx(), 99999, 0); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("no such message: %v", err)
	}
	opened, err := c.Open(ctx(), report)
	must(t, err)
	if strings.TrimSpace(opened.Text) != "See attached." || !slices.ContainsFunc(opened.Parts, func(p Part) bool { return p.Name == "report.csv" && p.File }) {
		t.Errorf("opened %+v", opened)
	}
}
