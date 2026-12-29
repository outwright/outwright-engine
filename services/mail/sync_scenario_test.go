// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// resyncOffer is what a fake offers of RFC 7162.
type resyncOffer string

const (
	offerQResync       resyncOffer = "qresync"
	offerCondstoreOnly resyncOffer = "condstore"
	offerNone          resyncOffer = "none"
)

var allOffers = []resyncOffer{offerQResync, offerCondstoreOnly, offerNone}

func (h *harness) offer(o resyncOffer) {
	switch o {
	case offerCondstoreOnly:
		h.imap.OfferCondstoreOnly()
	case offerNone:
		h.imap.OfferNoCondstore()
	}
}

func (h *harness) modseq(kind model.FolderKind) uint64 { return h.folder(kind).HighestModSeq }

func (h *harness) older(s *Syncer, folder model.FolderID) bool {
	h.t.Helper()
	more, err := s.Older(ctx(), folder, 1)
	must(h.t, err)
	return more
}

// FetchInbox brings in the Inbox's mail as SyncFolder does (the folder list first when the store
// has none), without sending the queued changes.
func (s *Syncer) FetchInbox(ctx context.Context) error {
	inbox, err := s.Inbox(ctx)
	if err != nil {
		return err
	}
	return s.bringIn(ctx, inbox.ID, false)
}

// syncerBatched is a syncer of the account whose batch is 3 messages, 2 before the owner's changes go.
func (h *harness) syncerBatched(shape func(*Config)) *Syncer {
	h.t.Helper()
	c := Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, batch: 3, batchPiece: 2}
	if shape != nil {
		shape(&c)
	}
	s := NewSyncer(c)
	h.t.Cleanup(s.Retire)
	return s
}

// withHeaders is a message of the given subject whose parts are the raw MIME body.
func withMIME(subject, body string) []byte {
	return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\n" +
		"Date: Thu, 05 Nov 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\n" + body + "\r\n")
}

func (h *harness) markOnServer(folder string, flags []string, on bool, uids ...uint32) {
	h.t.Helper()
	side := h.side(folder)
	must(h.t, side.SetFlags(ctx(), flags, uids, on))
	side.Logout(ctx())
}

func (h *harness) removeOnServer(folder string, uids ...uint32) {
	h.t.Helper()
	side := h.side(folder)
	must(h.t, side.SetFlags(ctx(), []string{`\Deleted`}, uids, true))
	must(h.t, side.Expunge(ctx(), uids))
	side.Logout(ctx())
}

// TestFirstSyncAndAUsersDay is a mailbox from its first sync through the changes a server makes
// to it, the window, older mail and the failures a sign-in meets.
func TestFirstSyncAndAUsersDay(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var mu sync.Mutex
	var told []model.MessageID
	s := h.syncerBatched(func(c *Config) {
		c.Changes = func(ch Change) { mu.Lock(); told = append(told, ch.Changed...); mu.Unlock() }
	})
	// Sent holds a message the owner wrote; the Inbox holds mail of every kind.
	h.imap.Deliver(msg{subject: "Plans", from: "jk@example.org", to: "bo@example.org", date: daysAgo(3), id: "s1@example.org"}.bytes(), "Sent", `\Seen`)
	h.imap.Deliver(msg{subject: "ten days", date: daysAgo(10), id: "ten@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old", date: daysAgo(120)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "early on the 90th day", date: daysAgo(90.4)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "late on the 91st day", date: daysAgo(90.6)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Weekly deals", from: "news@shop.example", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Bo's club news", from: "bo@example.org", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", from: "carl@lists.example", id: "r1@example.org", inReplyTo: "s1@example.org", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Möte", id: "p@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Sv: Möte", id: "c@example.org", inReplyTo: "p@example.org"}.bytes(), "INBOX")

	// 1. The first sync takes the 90 days, from the start of the 90th day, newest first.
	must(t, s.SyncFolders(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash} {
		h.folder(kind)
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	got := sortedSubjects(h.rows(model.FolderInbox))
	want := []string{"Bo's club news", "Möte", "Re: Plans", "Sv: Möte", "Weekly deals", "early on the 90th day", "ten days"}
	if !slices.Equal(got, want) {
		t.Fatalf("first sync held %v", got)
	}
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "ten days" && (r.Preview != "Hello there" || r.From.Email != "bo@example.org" || !r.Date.Equal(daysAgo(10).Truncate(time.Second))) {
			t.Errorf("row = %+v", r)
		}
	}

	// 2. A stranger's newsletter lands in Other; a newsletter from someone the owner writes to, a
	// reply from them, and a bulk reply in the owner's own thread, in Focused.
	sent := h.rows(model.FolderSent)[0]
	for _, r := range h.rows(model.FolderInbox) {
		wantClass := model.InboxFocused
		if r.Subject == "Weekly deals" {
			wantClass = model.InboxOther
		}
		if r.InboxClass != wantClass {
			t.Errorf("%q is %s", r.Subject, r.InboxClass)
		}
		// 3. Replies, in the batch of their parent or one after, share its thread.
		switch r.Subject {
		case "Sv: Möte", "Möte":
			if r.Thread != "p@example.org" {
				t.Errorf("%q is in thread %q", r.Subject, r.Thread)
			}
		case "Re: Plans":
			if r.Thread != sent.Thread {
				t.Errorf("the reply is in thread %q, the sent one in %q", r.Thread, sent.Thread)
			}
		}
	}

	// 4. Flags and removals made on the server reach the store; the body fetched is the whole
	// message and is found by its words; a message that is one file has an attachment.
	var read, gone uint32
	for _, m := range h.imap.Messages("INBOX") {
		switch headers(t, m.Data).Subject {
		case "ten days":
			read = m.UID
		case "Weekly deals":
			gone = m.UID
		}
	}
	h.markOnServer("INBOX", []string{`\Seen`, `\Flagged`}, true, read)
	h.removeOnServer("INBOX", gone)
	must(t, s.SyncFolder(ctx(), inbox))
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "Weekly deals" {
			t.Error("a removed message is held")
		}
		if r.Subject == "ten days" && (!r.IsRead || !r.IsFlagged) {
			t.Errorf("flags did not come: %+v", r)
		}
	}
	raw := msg{subject: "with body", body: "The whole text"}.bytes()
	h.imap.Deliver(raw, "INBOX")
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: The report\r\n"+
		"Date: Thu, 05 Nov 2026 10:00:00 +0000\r\nContent-Type: application/pdf; name=\"r.pdf\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n"), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	var withBody model.MessageRow
	for _, r := range h.rows(model.FolderInbox) {
		switch r.Subject {
		case "with body":
			withBody = r
		case "The report":
			if !r.HasAttachment {
				t.Error("a message that is one file has no attachment")
			}
		}
	}
	if withBody.HasBody {
		t.Fatal("a body before one was fetched")
	}
	must(t, s.FetchBody(ctx(), withBody.ID))
	if body, err := h.store.Body(ctx(), withBody.ID); err != nil || string(body) != string(raw) {
		t.Errorf("body = %q, %v", body, err)
	}
	if found, err := h.store.Search(ctx(), h.account.ID, "whole text", storeFilter(), 10); err != nil || len(found) != 1 {
		t.Errorf("search found %d, %v", len(found), err)
	}
	for _, m := range h.imap.Messages("INBOX") {
		if headers(t, m.Data).Subject == "with body" && slices.Contains(m.Flags, `\Seen`) {
			t.Error("fetching a body marked the message read on the server")
		}
	}

	// A head that runs past the sample is previewed from the text; the paperclip of the list is the
	// reader's, the signature alone is none.
	head := "<html><head><style>" + strings.Repeat("p { margin:13px 0; }\r\n", 400) + "</style></head><body>"
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Notice\r\nDate: "+
		daysAgo(1).Format(time.RFC1123Z)+"\r\nContent-Type: text/html; charset=utf-8\r\n\r\n"+
		head+"<p>Your key expires</p></body></html>"), "INBOX")
	signature := "Content-Type: application/pgp-signature; name=\"s.asc\"\r\nContent-Disposition: attachment; filename=\"s.asc\"\r\n\r\nSIG"
	signed := func(inner string) string {
		return "Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" + signature + "\r\n--s--"
	}
	h.imap.Deliver(withMIME("signed with a file", signed("Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n"+
		"--m\r\nContent-Type: text/plain\r\n\r\nNumbers.\r\n--m\r\nContent-Type: text/csv; name=\"d.csv\"\r\n"+
		"Content-Disposition: attachment; filename=\"d.csv\"\r\n\r\na,b\r\n--m--")), "INBOX")
	h.imap.Deliver(withMIME("signed, only text", signed("Content-Type: text/plain\r\n\r\nHello.")), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	c, _ := h.coordinator()
	for _, r := range h.rows(model.FolderInbox) {
		switch r.Subject {
		case "Notice":
			if r.Preview != "Your key expires" {
				t.Errorf("preview %q", r.Preview)
			}
		case "signed with a file", "signed, only text":
			must(t, s.FetchBody(ctx(), r.ID))
			read, _ := h.message(r.ID)
			opened, err := c.Open(ctx(), r.ID)
			must(t, err)
			parts := slices.ContainsFunc(opened.Parts, func(p Part) bool { return p.File })
			if r.HasAttachment != (r.Subject == "signed with a file") || read.HasAttachment != r.HasAttachment || parts != r.HasAttachment {
				t.Errorf("%s: listed %v, read %v, parts %v", r.Subject, r.HasAttachment, read.HasAttachment, parts)
			}
		}
	}

	// 5. An idle ends true on new mail, sees mail that came between a sync and itself, and a dead
	// connection is replaced by a new one.
	go func() {
		h.imap.WaitUntilIdling(t)
		h.imap.Deliver(mail("fresh"), "INBOX")
	}()
	if changed, err := s.Idle(ctx(), inbox); err != nil || !changed {
		t.Fatalf("idle: %v, %v", changed, err)
	}
	must(t, s.SyncFolder(ctx(), inbox))
	h.imap.Deliver(mail("in between"), "INBOX")
	watching, stop := context.WithCancel(ctx())
	var changed bool
	var err error
	wait.Returns(t, "the wait, which did not see the folder changed since the sync", func() { changed, err = s.Idle(watching, inbox) })
	stop()
	if err != nil || !changed {
		t.Errorf("mail between a sync and the idle: %v, %v", changed, err)
	}
	must(t, s.SyncFolder(ctx(), inbox))
	timers := &idleTimers{}
	idler := h.syncerBatched(func(c *Config) { c.IdleTimeout = time.Hour; c.idleTimer = timers.afterFunc })
	must(t, idler.SyncFolders(ctx()))
	idler.Disconnect()
	h.imap.DropNextConnection(idleCommandsBeforeDrop)
	first := make(chan error, 1)
	go func() { _, err := idler.Idle(ctx(), inbox); first <- err }()
	timers.next(t, time.Hour).fire()
	must(t, wait.Recv(t, "the first wait", first))
	if _, err := idler.Idle(ctx(), inbox); !breaks(err) {
		t.Fatalf("the dropped connection's wait: %v", err)
	}
	go func() {
		h.imap.WaitUntilIdling(t)
		h.imap.Deliver(mail("after the drop"), "INBOX")
	}()
	if changed, err := idler.Idle(ctx(), inbox); err != nil || !changed {
		t.Fatalf("the wait after the drop: %v, %v", changed, err)
	}

	// 7. FetchInbox brings new mail and leaves a queued read and a queued delete alone.
	must(t, s.FetchInbox(ctx()))
	var target model.MessageRow
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "after the drop" {
			target = r
		}
	}
	if target.ID == 0 {
		t.Fatal("FetchInbox did not bring the mail that came")
	}
	h.enqueue(model.SetRead(target.ID, true))
	h.imap.Deliver(mail("fresh again"), "INBOX")
	must(t, s.FetchInbox(ctx()))
	if got, _ := h.store.Message(ctx(), target.ID); !got.IsRead {
		t.Error("a queued read was undone")
	}
	if n := len(h.pending()); n != 1 {
		t.Errorf("%d queued", n)
	}
	// A message moved away while its change is queued is not fetched back.
	h.enqueue(model.Move(target.ID, model.FolderArchive))
	must(t, s.withLease(ctx(), RoleQueue, func(_ context.Context, c *imap.Client) error {
		_, err := s.syncMessages(ctx(), inbox, c, false)
		return err
	}))
	if got, _ := h.store.Message(ctx(), target.ID); got.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("the moved message is in folder %d", got.Folder)
	}

	// 6. A folder is read in batches, newest first; a body fetched between them waits for the
	// folder no longer; a renumbered folder stores nothing stale; a cut-short sync resumes.
	for _, f := range []string{"Big", "Renumbered", "Cut"} {
		h.imap.AddFolder(f, "")
		for i := range 8 {
			h.imap.Deliver(msg{subject: fmt.Sprintf("%s %d", f, i), id: fmt.Sprintf("%s%d@example.org", f, i)}.bytes(), f)
		}
	}
	must(t, s.SyncFolders(ctx()))
	big, renumbered, cut := h.folderAt("Big").ID, h.folderAt("Renumbered").ID, h.folderAt("Cut").ID
	between := newGate(t)
	s.betweenBatches = between.pass
	done := make(chan error, 1)
	go func() { done <- s.SyncFolder(ctx(), big) }()
	between.whenReached(t, "the first batch")
	firstBatch := h.rowsIn(big)
	if len(firstBatch) != 3 {
		t.Fatalf("the first batch held %d", len(firstBatch))
	}
	for _, r := range firstBatch {
		if r.UID < 6 {
			t.Errorf("the first batch holds uid %d, not the newest", r.UID)
		}
	}
	wait.Returns(t, "the open, which waited for the folder to be read whole", func() { err = s.FetchBody(ctx(), firstBatch[0].ID) })
	must(t, err)
	if n := len(h.rowsIn(big)); n >= 8 {
		t.Errorf("the folder was read whole first (%d)", n)
	}
	between.open()
	must(t, wait.Recv(t, "the sync", done))
	if n := len(h.rowsIn(big)); n != 8 {
		t.Errorf("%d rows", n)
	}
	renumberedOnce := false
	s.betweenBatches = func() {
		if !renumberedOnce {
			renumberedOnce = true
			h.imap.Renumber("Renumbered", 4242)
		}
	}
	must(t, s.SyncFolder(ctx(), renumbered))
	if n := len(h.rowsIn(renumbered)); n != 3 {
		t.Errorf("%d rows held under the old numbering, want the first batch's 3", n)
	}
	must(t, s.SyncFolder(ctx(), renumbered))
	server := map[uint32]string{}
	for _, m := range h.imap.Messages("Renumbered") {
		server[m.UID] = headers(t, m.Data).Subject
	}
	if rows := h.rowsIn(renumbered); len(rows) != 8 || h.folderAt("Renumbered").UIDValidity != 4242 {
		t.Errorf("%d rows after the next sync", len(rows))
	} else {
		for _, r := range rows {
			if server[r.UID] != r.Subject {
				t.Errorf("uid %d holds %q, the server's is %q", r.UID, r.Subject, server[r.UID])
			}
		}
	}
	cutOff, cancel := context.WithCancel(ctx())
	stopHere := newGate(t)
	s.betweenBatches = stopHere.pass
	go func() { done <- s.SyncFolder(cutOff, cut) }()
	stopHere.whenReached(t, "the first batch of the folder to be cut short")
	cancel()
	stopHere.open()
	wait.Recv(t, "the cut-short sync", done)
	if n := len(h.rowsIn(cut)); n >= 8 {
		t.Errorf("%d rows after the end", n)
	}
	s.betweenBatches = nil
	must(t, s.SyncFolder(ctx(), cut))
	if n := len(h.rowsIn(cut)); n != 8 {
		t.Errorf("%d rows", n)
	}

	// UIDVALIDITY changes: the folder is fetched again, never mixing old rows with new numbers.
	before, _ := h.store.FolderIndexRange(ctx(), cut, 1, math.MaxUint32, math.MaxInt)
	h.imap.SetUIDValidity("Cut", 777)
	must(t, s.SyncFolder(ctx(), cut))
	after, _ := h.store.FolderIndexRange(ctx(), cut, 1, math.MaxUint32, math.MaxInt)
	if len(after) != 8 || h.folderAt("Cut").UIDValidity != 777 {
		t.Errorf("held %d under uidvalidity %d", len(after), h.folderAt("Cut").UIDValidity)
	}
	for _, id := range after {
		if slices.Contains(slices.Collect(mapValues(before)), id) {
			t.Errorf("row %d kept across the renumbering", id)
		}
	}

	// 8. An unchanged folder asks nothing again; what the server held back is asked of only the
	// held span; a rewound modseq and a refused select fall back to the full reconcile.
	must(t, s.SyncFolder(ctx(), inbox))
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), inbox))
	if n := countServed(h.imap.ServedCommands(), "UID SEARCH"); n != 0 {
		t.Errorf("%d searches of an unchanged folder", n)
	}
	if served := h.imap.ServedCommands(); slices.ContainsFunc(served, func(c string) bool { return strings.Contains(c, "FLAGS") }) {
		t.Errorf("a flag fetch for an unchanged folder: %v", served)
	}
	h.markOnServer("INBOX", []string{`\Seen`}, true, h.imap.Messages("INBOX")[len(h.imap.Messages("INBOX"))-1].UID)
	h.imap.RewindModSeq("INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	last := h.rows(model.FolderInbox)
	if !last[len(last)-1].IsRead {
		t.Error("a rewound modseq did not run the full reconcile")
	}
	h.imap.RefuseNextQResyncSelect()
	h.markOnServer("INBOX", []string{`\Flagged`}, true, h.imap.Messages("INBOX")[0].UID)
	if err := s.SyncFolder(ctx(), inbox); err == nil || h.modseq(model.FolderInbox) != 0 {
		t.Fatalf("a refused QRESYNC select: %v, modseq %d", err, h.modseq(model.FolderInbox))
	}
	must(t, s.SyncFolder(ctx(), inbox))
	if !h.rows(model.FolderInbox)[0].IsFlagged {
		t.Error("the sync after a refused select did not bring the flag")
	}
	// A folder held whole that has only grown since brings its new mail, and a message the store
	// lost meanwhile (removed here only) comes back with the next new mail.
	h.imap.Deliver(msg{subject: "Came after", date: daysAgo(0.2)}.bytes(), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	if !slices.Contains(sortedSubjects(h.rows(model.FolderInbox)), "Came after") {
		t.Fatal("new mail after a sync that held the folder whole did not come")
	}
	lost := h.rows(model.FolderInbox)[len(h.rows(model.FolderInbox))-1]
	must(t, h.store.RemoveMessages(ctx(), inbox, []uint32{lost.UID}))
	h.imap.Deliver(msg{subject: "Came last", date: daysAgo(0.1)}.bytes(), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Contains(got, lost.Subject) || !slices.Contains(got, "Came last") {
		t.Fatalf("after mail lost here and new mail: %v", got)
	}

	// 10. Older mail comes a page at a time, newest first, whatever is held already.
	h.imap.Deliver(msg{subject: "three months", date: daysAgo(100)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "seven months", date: daysAgo(200)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "eight years", date: daysAgo(3_000)}.bytes(), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	if slices.Contains(subjects(h.rows(model.FolderInbox)), "three months") {
		t.Fatal("older mail came with the window")
	}
	if !h.older(s, inbox) || !slices.Contains(subjects(h.rows(model.FolderInbox)), "three months") {
		t.Error("the first page of older mail")
	}
	if found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"seven months"}}, 5); err != nil || len(found) != 1 {
		t.Fatalf("server search found %d, %v", len(found), err)
	}
	if h.older(s, inbox) || !slices.Contains(subjects(h.rows(model.FolderInbox)), "eight years") {
		t.Error("mail found by a search stopped the paging, or more came after the oldest")
	}
	must(t, s.SyncFolder(ctx(), inbox))
	for _, subject := range []string{"three months", "seven months", "eight years"} {
		if !slices.Contains(subjects(h.rows(model.FolderInbox)), subject) {
			t.Errorf("a later sync let go of %q", subject)
		}
	}

	// 11. The owner's window is what a sync brings; a wider one takes older mail of an unchanged
	// folder, a narrower one lets go of nothing; a message the store lost comes back.
	h.imap.AddFolder("Window", "")
	h.imap.Deliver(msg{subject: "recent", date: daysAgo(1)}.bytes(), "Window")
	h.imap.Deliver(msg{subject: "older", date: daysAgo(100)}.bytes(), "Window")
	must(t, s.SyncFolders(ctx()))
	win := h.folderAt("Window").ID
	must(t, s.SyncFolder(ctx(), win))
	if got := subjects(h.rowsIn(win)); !slices.Equal(got, []string{"recent"}) {
		t.Fatalf("the default window: %v", got)
	}
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 120))
	must(t, s.SyncFolder(ctx(), win))
	if got := sortedSubjects(h.rowsIn(win)); !slices.Equal(got, []string{"older", "recent"}) {
		t.Fatalf("a 120-day window: %v", got)
	}
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 30))
	must(t, s.SyncFolder(ctx(), win))
	if n := len(h.rowsIn(win)); n != 2 {
		t.Fatalf("a narrower window let go of mail: %d held", n)
	}
	must(t, h.store.RemoveMessage(ctx(), h.rowsIn(win)[0].ID))
	must(t, s.SyncFolder(ctx(), win))
	if n := len(h.rowsIn(win)); n != 2 {
		t.Errorf("a message lost here did not come back: %d held", n)
	}
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 90))

	// 12. A phishing mark is taken at sync and at resync, told as a change, and kept on a queued report.
	pUID := h.imap.Deliver(mail("suspect"), "Window")
	must(t, s.SyncFolder(ctx(), win))
	var suspect model.MessageRow
	for _, r := range h.rowsIn(win) {
		if r.Subject == "suspect" {
			suspect = r
		}
	}
	h.markOnServer("Window", []string{`$Phishing`}, true, pUID)
	must(t, s.SyncFolder(ctx(), win))
	if got, _ := h.message(suspect.ID); !got.IsPhishing {
		t.Fatal("not marked")
	}
	mu.Lock()
	wasTold := slices.Contains(told, suspect.ID)
	mu.Unlock()
	if !wasTold {
		t.Error("the mark was not told")
	}
	h.markOnServer("Window", []string{`$Phishing`}, false, pUID)
	must(t, s.SyncFolder(ctx(), win))
	if got, _ := h.message(suspect.ID); got.IsPhishing {
		t.Fatal("still marked")
	}
	h.enqueue(model.MoveReported(suspect.ID, model.FolderInbox, model.ReportPhishing))
	h.markOnServer("Window", []string{`\Seen`}, true, pUID)
	must(t, s.withLease(ctx(), RoleQueue, func(_ context.Context, c *imap.Client) error {
		_, err := s.syncMessages(ctx(), win, c, false)
		return err
	}))
	if got, _ := h.message(suspect.ID); !got.IsPhishing {
		t.Error("a fetch took the mark of a queued report away")
	}

	// 9. A missing password is said without connecting; a wrong one's error carries nothing secret.
	logins := h.imap.LoginAttempts()
	must(t, h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	if err := h.syncerBatched(nil).SyncFolders(ctx()); !errors.Is(err, ErrNoPassword) || h.imap.LoginAttempts() != logins {
		t.Errorf("a missing password: %v, %d logins", err, h.imap.LoginAttempts()-logins)
	}
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("hunter2-wrong")))
	err = h.syncerBatched(nil).SyncFolders(ctx())
	if !errors.Is(err, imap.ErrAuthenticationFailed) || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "hunter2") {
		t.Errorf("a wrong password: %v", err)
	}
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))

	// A sync whose context has ended touches nothing; a wait for the account's turn ends at once
	// when its context does, leaving the turn to whoever comes next.
	logins = h.imap.LoginAttempts()
	ended, endIt := context.WithCancel(ctx())
	endIt()
	if err := s.SyncFolders(ended); !errors.Is(err, ErrCancelled) || h.imap.LoginAttempts() != logins {
		t.Errorf("an ended context: %v", err)
	}
	h.imap.ForgetServedCommands()
	h.imap.HoldSelects("INBOX")
	holder := make(chan error, 1)
	go func() { holder <- s.SyncFolder(ctx(), inbox) }()
	wait.Until(t, "the holder to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	waiting, giveUp := context.WithCancel(ctx())
	waiter := make(chan error, 1)
	go func() { waiter <- s.SyncFolders(waiting) }()
	wait.Until(t, "the waiter to wait for the turn", func() bool { return h.lock.Waiting() == 1 })
	giveUp()
	if err := wait.Recv(t, "the cancelled waiter", waiter); !errors.Is(err, ErrCancelled) {
		t.Errorf("a cancelled wait: %v", err)
	}
	h.imap.ReleaseSelects()
	must(t, wait.Recv(t, "the holder", holder))
	// A connection still opening across a disconnect is closed, not kept.
	s.Disconnect()
	others := h.imap.OpenSessions()
	login := newGate(t)
	h.imap.OnLogin(login.pass)
	idling := make(chan error, 1)
	go func() { _, err := s.Idle(ctx(), inbox); idling <- err }()
	login.whenReached(t, "the IDLE's connection to sign in")
	s.Disconnect()
	login.open()
	if err := wait.Recv(t, "the IDLE", idling); err == nil {
		t.Error("the IDLE ran on a connection opened across a disconnect")
	}
	wait.Until(t, "the connection opened across the disconnect to close", func() bool { return h.imap.OpenSessions() <= others })

	// A server that gives way in each of the three offers of RFC 7162 reads the same: flags and
	// removals reach the store, a held span is all that is asked, and many removed at once leave
	// an ordinary folder.
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) { serverOffers(t, o) })
	}

	// A day's use of one syncer stays well under a server's connection limit.
	day := newHarness(t)
	day.imap.KeepDovecotLimits(0, 0)
	for i := range 6 {
		day.imap.Deliver(mail(fmt.Sprintf("Mail %d", i)), "INBOX")
	}
	phone := day.syncerBatched(func(c *Config) { c.Budget = PhoneBudget })
	must(t, phone.SyncFolders(ctx()))
	dayInbox := day.folder(model.FolderInbox).ID
	must(t, phone.SyncFolder(ctx(), dayInbox))
	for range 3 {
		idle, stopIdle := context.WithCancel(ctx())
		ended := make(chan struct{})
		go func() { _, _ = phone.Idle(idle, dayInbox); close(ended) }()
		day.imap.WaitUntilIdling(t)
		must(t, phone.FetchBody(ctx(), day.rows(model.FolderInbox)[0].ID))
		_, err := phone.SearchServer(ctx(), ServerQuery{Words: []string{"Mail"}}, 10)
		must(t, err)
		must(t, phone.SyncFolder(ctx(), dayInbox))
		stopIdle()
		<-ended
		phone.Disconnect()
	}
	if n := day.imap.LimitRefusals(); n != 0 || day.imap.PeakSignedIn() > 2 {
		t.Errorf("%d refusals, peak %d signed in", n, day.imap.PeakSignedIn())
	}
}

// serverOffers is a small mailbox against a server offering o of RFC 7162.
func serverOffers(t *testing.T, o resyncOffer) {
	h := newHarness(t)
	h.offer(o)
	h.imap.AddFolder("Support", "")
	var uids []uint32
	for day := range 12 {
		uids = append(uids, h.imap.Deliver(msg{subject: fmt.Sprintf("case %d", day), date: daysAgo(float64(day*10 + 1))}.bytes(), "Support"))
	}
	s := h.syncerBatched(func(c *Config) { c.indexPage = 2 })
	must(t, s.SyncFolders(ctx()))
	support := h.folderAt("Support").ID
	read := 0
	s.indexRead = func(n int) { read += n }
	must(t, s.SyncFolder(ctx(), support))
	must(t, s.SyncFolder(ctx(), support))
	// Nothing changed: no search of what is held.
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), support))
	if n := countServed(h.imap.ServedCommands(), "UID SEARCH"); n != 0 && o == offerQResync {
		t.Errorf("%d searches of an unchanged folder", n)
	}
	for h.older(s, support) {
	}
	if n := len(h.rowsIn(support)); n != 12 {
		t.Fatalf("held %d", n)
	}
	// One read and flagged elsewhere, half removed (some moved, some expunged), one undeleted.
	h.markOnServer("Support", []string{`\Seen`, `\Flagged`}, true, uids[1])
	var gone, kept []uint32
	for i, uid := range uids {
		if i%2 == 0 {
			gone = append(gone, uid)
		} else {
			kept = append(kept, uid)
		}
	}
	side := h.side("Support")
	_, err := side.Move(ctx(), gone[:3], "Trash")
	must(t, err)
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, gone[3:], true))
	must(t, side.Expunge(ctx(), gone[3:]))
	side.Logout(ctx())
	h.imap.ForgetServedCommands()
	read = 0
	must(t, s.SyncFolder(ctx(), support))
	// A reconcile reads the held messages a page at a time (2 here); with QRESYNC only the
	// vanished are looked up, never the folder held.
	if o == offerQResync && read > len(gone) {
		t.Errorf("read %d held messages for %d vanished", read, len(gone))
	}
	if o == offerNone {
		flagFetches := 0
		for _, c := range h.imap.ServedCommands() {
			if _, after, ok := strings.Cut(c, "UID FETCH "); ok && strings.HasSuffix(after, "(UID FLAGS)") {
				flagFetches++
				if set, _, _ := strings.Cut(after, " "); uidCount(set) > 2 {
					t.Errorf("one flag fetch named more than a page: %q", c)
				}
			}
		}
		if flagFetches < 3 {
			t.Errorf("%d flag fetches for %d held two at a time", flagFetches, 12)
		}
	}
	index, err := h.store.FolderIndexRange(ctx(), support, 1, math.MaxUint32, math.MaxInt)
	must(t, err)
	if got := uidsOf(index); !slices.Equal(got, kept) {
		t.Errorf("held %v, want %v", got, kept)
	}
	if r, err := h.store.Message(ctx(), index[uids[1]]); err != nil || !r.IsRead || !r.IsFlagged {
		t.Errorf("flags did not come: %+v, %v", r, err)
	}
	// Marked \Deleted without an expunge it leaves; unmarked it returns.
	h.markOnServer("Support", []string{`\Deleted`}, true, uids[3])
	must(t, s.SyncFolder(ctx(), support))
	must(t, s.SyncFolder(ctx(), support))
	if n := len(h.rowsIn(support)); n != len(kept)-1 {
		t.Errorf("held %d with one marked deleted", n)
	}
	h.markOnServer("Support", []string{`\Deleted`}, false, uids[3])
	must(t, s.SyncFolder(ctx(), support))
	must(t, s.SyncFolder(ctx(), support))
	if n := len(h.rowsIn(support)); n != len(kept) {
		t.Errorf("held %d once the mark is off", n)
	}
	// The held span is all that is asked about.
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), support))
	served := h.imap.ServedCommands()
	if o == offerQResync && !slices.ContainsFunc(served, func(c string) bool { return strings.Contains(c, "QRESYNC") }) {
		t.Errorf("no QRESYNC select in %v", served)
	}
}

func mapValues(m map[uint32]model.MessageID) func(func(model.MessageID) bool) {
	return func(yield func(model.MessageID) bool) {
		for _, v := range m {
			if !yield(v) {
				return
			}
		}
	}
}

// idleCommandsBeforeDrop is one wait on a new connection: LOGIN, ENABLE, SELECT, IDLE and DONE.
const idleCommandsBeforeDrop = 5

// uidCount is how many uids a UID set such as `3:4,7` names.
func uidCount(set string) int {
	n := 0
	for part := range strings.SplitSeq(set, ",") {
		var lo, hi int
		if _, err := fmt.Sscanf(part, "%d:%d", &lo, &hi); err == nil {
			n += hi - lo + 1
			continue
		}
		n++
	}
	return n
}
