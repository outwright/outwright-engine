// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// SyncTests.firstSyncFetchesNinetyDays
func TestTheFirstSyncFetchesNinetyDays(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "ten days", date: daysAgo(10)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old", date: daysAgo(120)}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash} {
		h.folder(kind)
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	rows := h.rows(model.FolderInbox)
	if got := subjects(rows); !slices.Equal(got, []string{"ten days"}) {
		t.Fatalf("subjects = %v", got)
	}
	r := rows[0]
	if r.Preview != "Hello there" || r.From.Email != "bo@example.org" || !r.Date.Equal(daysAgo(10).Truncate(time.Second)) {
		t.Errorf("row = %+v", r)
	}
}

// An HTML mail whose head runs past the sample a sync fetches gets its preview from its text, as
// the owner reads it, not from what its head holds.
func TestAnHTMLMailWithALongHeadIsPreviewedFromItsText(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	head := "<html><head><!--[if mso]><o:PixelsPerInch>96</o:PixelsPerInch><![endif]--><style>" +
		strings.Repeat("p { margin:13px 0; }\r\n", 400) + "</style></head><body>"
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Notice\r\nDate: "+
		daysAgo(1).Format(time.RFC1123Z)+"\r\nContent-Type: text/html; charset=utf-8\r\n\r\n"+
		head+"<p>Your key expires</p></body></html>"), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if rows := h.rows(model.FolderInbox); len(rows) != 1 || rows[0].Preview != "Your key expires" {
		t.Fatalf("rows = %+v", rows)
	}
}

// SyncTests.windowStartsAtTheStartOfTheNinetiethDay: 90 days before 6 Nov 12:00 is 8 Aug 12:00;
// IMAP's SINCE counts the whole of 8 Aug.
func TestTheWindowStartsAtTheStartOfTheNinetiethDay(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "early on the 90th day", date: daysAgo(90.4)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "late on the 91st day", date: daysAgo(90.6)}.bytes(), "INBOX")
	h.synced()
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"early on the 90th day"}) {
		t.Errorf("subjects = %v", got)
	}
}

// SyncTests.uidValidityChangeRefetchesFolder, and the plan's Review Focus: a changed UIDVALIDITY
// drops what was held and fetches the folder again, never mixing old rows with new uids.
func TestAChangedUIDValidityRefetchesTheFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	before, err := h.store.FolderIndexRange(ctx(), inbox, 1, math.MaxUint32, math.MaxInt)
	must(t, err)
	if len(before) != 2 {
		t.Fatalf("held %d", len(before))
	}
	h.imap.SetUIDValidity("INBOX", 4242)
	h.imap.Deliver(mail("c"), "INBOX")
	must(t, s.SyncFolder(ctx(), inbox))
	index, err := h.store.FolderIndexRange(ctx(), inbox, 1, math.MaxUint32, math.MaxInt)
	must(t, err)
	var server []uint32
	for _, m := range h.imap.Messages("INBOX") {
		server = append(server, m.UID)
	}
	if got := uidsOf(index); !slices.Equal(got, server) {
		t.Errorf("uids = %v, server %v", got, server)
	}
	for _, id := range index {
		for _, old := range before {
			if id == old {
				t.Errorf("row %d kept across the renumbering", id)
			}
		}
	}
	if v := h.folder(model.FolderInbox).UIDValidity; v != 4242 {
		t.Errorf("uidvalidity = %d", v)
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("subjects = %v", got)
	}
}

// A folder the server renumbers between two batches of new mail stores nothing of the later batch
// under the old numbering: the fetch ends, and the next sync brings the folder in under the new.
func TestAFolderRenumberedBetweenBatchesStoresNothingStale(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	total := batch + 20
	for i := range total {
		h.imap.Deliver(mail(fmt.Sprintf("m%03d", i)), "INBOX")
	}
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	renumbered := false
	s.betweenBatches = func() {
		if !renumbered {
			renumbered = true
			h.imap.Renumber("INBOX", 4242)
		}
	}
	must(t, s.SyncFolder(ctx(), inbox))
	if !renumbered {
		t.Fatal("the folder came in one batch")
	}
	if n := len(h.rows(model.FolderInbox)); n != batch {
		t.Errorf("%d rows held under the old numbering, want the first batch's %d", n, batch)
	}
	must(t, s.SyncFolder(ctx(), inbox))
	if v := h.folder(model.FolderInbox).UIDValidity; v != 4242 {
		t.Errorf("uidvalidity = %d", v)
	}
	server := map[uint32]string{}
	for _, m := range h.imap.Messages("INBOX") {
		server[m.UID] = headers(t, m.Data).Subject
	}
	rows := h.rows(model.FolderInbox)
	if len(rows) != total {
		t.Errorf("%d rows after the next sync, want %d", len(rows), total)
	}
	for _, r := range rows {
		if server[r.UID] != r.Subject {
			t.Errorf("uid %d holds %q, the server's is %q", r.UID, r.Subject, server[r.UID])
		}
	}
}

// A folder's new mail comes in newest first: the first batch is the newest mail, so what the
// owner reads first is in the list first, however large the folder and however short the time to
// sync it (a phone in the background).
func TestNewMailComesInNewestFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	total := batch + 20
	for i := range total {
		h.imap.Deliver(mail(fmt.Sprintf("m%03d", i)), "INBOX")
	}
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	var first []uint32
	s.betweenBatches = func() {
		if first == nil {
			for _, r := range h.rows(model.FolderInbox) {
				first = append(first, r.UID)
			}
		}
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if len(first) != batch {
		t.Fatalf("the first batch held %d", len(first))
	}
	var uids []uint32
	for _, m := range h.imap.Messages("INBOX") {
		uids = append(uids, m.UID)
	}
	slices.Sort(uids)
	slices.Sort(first)
	if newest := uids[len(uids)-batch:]; !slices.Equal(first, newest) {
		t.Errorf("the first batch was %v..%v, want the newest %v..%v", first[0], first[len(first)-1], newest[0], newest[len(newest)-1])
	}
	if n := len(h.rows(model.FolderInbox)); n != total {
		t.Errorf("%d rows", n)
	}
}

// SyncTests.newsletterFromStrangerLandsInOther
func TestANewsletterFromAStrangerLandsInOther(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Weekly deals", from: "news@shop.example", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Lunch?", from: "stranger@example.org"}.bytes(), "INBOX")
	h.synced()
	for _, r := range h.rows(model.FolderInbox) {
		want := model.InboxFocused
		if r.Subject == "Weekly deals" {
			want = model.InboxOther
		}
		if r.InboxClass != want {
			t.Errorf("%q is %s", r.Subject, r.InboxClass)
		}
	}
}

// SyncTests.replyFromCorrespondentLandsInFocused
func TestAReplyFromACorrespondentLandsInFocused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Plans", from: "jk@example.org", to: "bo@example.org", date: daysAgo(3), id: "s1@example.org"}.bytes(), "Sent", `\Seen`)
	h.imap.Deliver(msg{subject: "Club news", from: "bo@example.org", list: true}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Re: Plans", from: "carl@lists.example", id: "r1@example.org", inReplyTo: "s1@example.org", list: true}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	sent := h.rows(model.FolderSent)
	for _, r := range h.rows(model.FolderInbox) {
		// Bulk, but from somebody the owner writes to; bulk from a stranger, but a reply in a
		// thread the owner took part in.
		if r.InboxClass != model.InboxFocused {
			t.Errorf("%q is %s", r.Subject, r.InboxClass)
		}
		if r.Subject == "Re: Plans" && r.Thread != sent[0].Thread {
			t.Errorf("the reply is in thread %q, the sent one in %q", r.Thread, sent[0].Thread)
		}
	}
}

// SyncTests.repliesInOneBatchJoinTheirParentsThread
func TestRepliesInOneBatchJoinTheirParentsThread(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Möte", id: "p@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Sv: Möte", id: "c@example.org", inReplyTo: "p@example.org"}.bytes(), "INBOX")
	h.synced()
	for _, r := range h.rows(model.FolderInbox) {
		if r.Thread != "p@example.org" {
			t.Errorf("%q is in %q", r.Subject, r.Thread)
		}
	}
}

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

// SyncTests.serverChangesToFlagsAndRemovalsReachTheStore
func TestServerChangesToFlagsAndRemovalsReachTheStore(t *testing.T) {
	t.Parallel()
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			read := h.imap.Deliver(mail("read elsewhere"), "INBOX")
			gone := h.imap.Deliver(mail("deleted elsewhere"), "INBOX")
			old := h.imap.Deliver(msg{subject: "old but kept", date: daysAgo(200)}.bytes(), "INBOX")
			s := h.synced()
			if n := len(h.rows(model.FolderInbox)); n != 2 {
				t.Fatalf("held %d", n)
			}
			side := h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`\Seen`, `\Flagged`}, []uint32{read}, true))
			must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{gone}, true))
			must(t, side.Expunge(ctx(), []uint32{gone}))
			must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{old}, true))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
			rows := h.rows(model.FolderInbox)
			if len(rows) != 1 || rows[0].UID != read || !rows[0].IsRead || !rows[0].IsFlagged {
				t.Errorf("rows = %+v", rows)
			}
		})
	}
}

// SyncTests.fetchBodyKeepsTheWholeMessage
func TestFetchBodyKeepsTheWholeMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	raw := msg{subject: "with body", body: "The whole text"}.bytes()
	h.imap.Deliver(raw, "INBOX")
	s := h.synced()
	row := h.rows(model.FolderInbox)[0]
	if row.HasBody {
		t.Fatal("a body before fetching one")
	}
	must(t, s.FetchBody(ctx(), row.ID))
	body, err := h.store.Body(ctx(), row.ID)
	must(t, err)
	if !bytes.Equal(body, raw) {
		t.Errorf("body = %q", body)
	}
	if got, _ := h.store.Message(ctx(), row.ID); !got.HasBody {
		t.Error("no body marked")
	}
	// Fetching for a body does not mark the message read on the server.
	if slices.Contains(h.imap.Messages("INBOX")[0].Flags, `\Seen`) {
		t.Error("marked read on the server")
	}
	// The body's words are found by search.
	found, err := h.store.Search(ctx(), h.account.ID, "whole text", storeFilter(), 10)
	must(t, err)
	if len(found) != 1 {
		t.Errorf("search found %d", len(found))
	}
}

// SyncTests.idleInboxReturnsTrueOnNewMail
func TestAnIdleReturnsTrueOnNewMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	go func() {
		h.imap.WaitUntilIdling()
		h.imap.Deliver(mail("fresh"), "INBOX")
	}()
	changed, err := s.Idle(ctx(), h.folder(model.FolderInbox).ID)
	must(t, err)
	if !changed {
		t.Error("no change seen")
	}
}

// SyncTests.missingPasswordIsReportedWithoutConnecting
func TestAMissingPasswordIsSaidWithoutConnecting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	err := h.syncer().SyncFolders(ctx())
	if !errors.Is(err, ErrNoPassword) {
		t.Fatalf("err = %v", err)
	}
	if n := h.imap.LoginAttempts(); n != 0 {
		t.Errorf("%d logins", n)
	}
}

// SyncTests.wrongPasswordErrorDoesNotCarryIt
func TestAWrongPasswordsErrorDoesNotCarryIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("hunter2-wrong")))
	err := h.syncer().SyncFolders(ctx())
	if !errors.Is(err, imap.ErrAuthenticationFailed) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), "hunter2") {
		t.Error("the password is in the error")
	}
}

// ExpiryTests.aCancelledRefreshStopsBeforeTouchingTheServer
func TestAnEndedContextStopsBeforeTouchingTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, cancel := context.WithCancel(ctx())
	cancel()
	if err := h.syncer().SyncFolders(c); !errors.Is(err, ErrCancelled) {
		t.Errorf("err = %v", err)
	}
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	if n := h.imap.LoginAttempts(); n != 0 || len(folders) != 0 {
		t.Errorf("%d logins, %d folders", n, len(folders))
	}
}

// LockTests.aCancelledWaitForTheAccountEndsAtOnce: an operation waiting for the account's turn
// gives up at once when its ctx ends, and leaves the turn to whoever comes next.
func TestAWaitForTheAccountEndsAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Slow", id: "slow@example.org"}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	// The holder's SELECT is held, its turn taken.
	h.imap.ForgetServedCommands()
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	holder := make(chan error, 1)
	go func() { holder <- s.SyncFolder(ctx(), inbox) }()
	wait.Until(t, "the holder to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	c, cancel := context.WithCancel(ctx())
	waiter := make(chan error, 1)
	go func() { waiter <- s.SyncFolders(c) }()
	wait.Until(t, "the waiter to wait for the turn", func() bool { return h.lock.Waiting() == 1 })
	cancel()
	// The turn is still held: the waiter gives up without it.
	if err := wait.Recv(t, "the cancelled waiter, which waited for the turn", waiter); !errors.Is(err, ErrCancelled) {
		t.Errorf("err = %v", err)
	}
	h.imap.ReleaseSelects()
	must(t, wait.Recv(t, "the holder", holder))
	must(t, s.SyncFolders(ctx()))
}

// LockTests.aConnectionOpenedDuringADisconnectIsNotKept: a connection still being opened when
// the account is disconnected is closed, not kept for an IDLE nothing will end.
func TestAConnectionOpenedDuringADisconnectIsNotKept(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	s.Disconnect()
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
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
}

// DovecotLimitsSyncTests, for one syncer: an account holds its main connection and its IDLE,
// and a disconnect lets them go as new ones come, so it never nears Dovecot's limit.
func TestADaysUseStaysWellUnderTheConnectionLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.KeepDovecotLimits(0, 0)
	for i := range 30 {
		h.imap.Deliver(mail(fmt.Sprintf("Mail %d", i)), "INBOX")
	}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, Budget: PhoneBudget})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	inbox := h.folder(model.FolderInbox).ID
	for range 3 {
		c, cancel := context.WithCancel(ctx())
		done := make(chan struct{})
		go func() { _, _ = s.Idle(c, inbox); close(done) }()
		h.imap.WaitUntilIdling()
		rows := h.rows(model.FolderInbox)
		must(t, s.FetchBody(ctx(), rows[0].ID))
		_, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"Mail"}}, 10)
		must(t, err)
		must(t, s.SyncFolder(ctx(), inbox))
		cancel()
		<-done
		s.Disconnect()
	}
	if n := h.imap.LimitRefusals(); n != 0 {
		t.Errorf("%d refusals", n)
	}
	if n := h.imap.PeakSignedIn(); n > 2 {
		t.Errorf("peak %d signed in", n)
	}
}

// FolderListTests.listWithoutInboxKeepsEverything
func TestAListWithoutAnInboxKeepsEverything(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("keep me"), "INBOX")
	s := h.synced()
	before, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	h.imap.LeaveOutOfList("INBOX")
	if err := s.SyncFolders(ctx()); err == nil {
		t.Fatal("a list without an Inbox was taken")
	}
	after, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	if len(after) != len(before) || len(h.rows(model.FolderInbox)) != 1 {
		t.Errorf("folders %d → %d", len(before), len(after))
	}
}

// FolderListTests.aListedFolderKeepsTheServersDelimiter
func TestAListedFolderKeepsTheServersDelimiter(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Projects", "")
	h.imap.AddFolder("Projects/Old", "")
	h.synced()
	old := h.folderAt("Projects/Old")
	if old.Name != "Old" || old.Delimiter != "/" {
		t.Errorf("folder = %+v", old)
	}
}

// ThreadingSyncTests.aReplySyncedBeforeItsParentJoinsItsConversation
func TestAReplySyncedBeforeItsParentJoinsItsConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Re: Plans", from: "jk@example.org", to: "bo@example.org", id: "reply@example.org", inReplyTo: "parent@example.org"}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "Plans", date: daysAgo(2), id: "parent@example.org"}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	// Sent first, as a refresh does: the reply comes before the message it answers.
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	reply, parent := h.rows(model.FolderSent)[0], h.rows(model.FolderInbox)[0]
	if reply.Thread != parent.Thread {
		t.Errorf("threads %q and %q", reply.Thread, parent.Thread)
	}
	thread, err := h.store.Thread(ctx(), h.account.ID, parent.Thread, 0)
	must(t, err)
	if len(thread) != 2 {
		t.Errorf("thread of %d", len(thread))
	}
}

// ThreadingSyncTests.aLaterBatchBringsItsAnswersIntoTheParentsThread
func TestALaterBatchBringsItsAnswersIntoTheParentsThread(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for i := range batch + 5 {
		h.imap.Deliver(msg{subject: "Re: Big", id: fmt.Sprintf("r%d@example.org", i), inReplyTo: "root@example.org"}.bytes(), "INBOX")
	}
	h.imap.Deliver(msg{subject: "Big", date: daysAgo(3), id: "root@example.org"}.bytes(), "INBOX")
	h.synced()
	rows := h.rows(model.FolderInbox)
	threads := map[model.ThreadID]bool{}
	for _, r := range rows {
		threads[r.Thread] = true
	}
	if len(rows) != batch+6 || len(threads) != 1 {
		t.Errorf("%d rows in %d threads", len(rows), len(threads))
	}
}

// BatchTests.aBodyIsFetchedBetweenTheBatchesOfALargeFolder
func TestABodyIsFetchedBetweenTheBatchesOfALargeFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	total := batch*2 + 1
	for i := range total {
		h.imap.Deliver(msg{subject: fmt.Sprintf("Number %d", i), id: fmt.Sprintf("n%d@example.org", i)}.bytes(), "INBOX")
	}
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	// The sync is held before its second batch until the body has come.
	between := newGate(t)
	s.betweenBatches = between.pass
	inbox := h.folder(model.FolderInbox).ID
	done := make(chan error, 1)
	go func() { done <- s.SyncFolder(ctx(), inbox) }()
	between.whenReached(t, "the first batch")
	opened := h.rows(model.FolderInbox)[0]
	var err error
	wait.Returns(t, "the open, which waited for the folder to be read whole", func() { err = s.FetchBody(ctx(), opened.ID) })
	must(t, err)
	// The body came while the folder was still being read.
	if n := len(h.rows(model.FolderInbox)); n >= total {
		t.Errorf("the folder was read whole first (%d)", n)
	}
	between.open()
	must(t, wait.Recv(t, "the sync", done))
	if n := len(h.rows(model.FolderInbox)); n != total {
		t.Errorf("%d rows", n)
	}
}

// BatchTests.aCancelledSyncStopsBetweenBatches: a sync whose ctx ends fetches no further batch;
// the next one brings in the rest.
func TestASyncWhoseContextEndsStopsBetweenBatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	total := batch * 3
	for i := range total {
		h.imap.Deliver(msg{subject: fmt.Sprintf("Number %d", i), id: fmt.Sprintf("n%d@example.org", i)}.bytes(), "INBOX")
	}
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	// The sync is held before its second batch; its ctx ends there.
	between := newGate(t)
	s.betweenBatches = between.pass
	inbox := h.folder(model.FolderInbox).ID
	c, cancel := context.WithCancel(ctx())
	done := make(chan error, 1)
	go func() { done <- s.SyncFolder(c, inbox) }()
	between.whenReached(t, "the first batch")
	cancel()
	between.open()
	wait.Recv(t, "the sync", done)
	if n := len(h.rows(model.FolderInbox)); n >= total {
		t.Errorf("%d rows after the end", n)
	}
	s.betweenBatches = nil
	must(t, s.SyncFolder(ctx(), inbox))
	if n := len(h.rows(model.FolderInbox)); n != total {
		t.Errorf("%d rows", n)
	}
}

// BatchTests.aMessageThatIsOneFileIsMarkedAsHavingAnAttachment
func TestAMessageThatIsOneFileHasAnAttachment(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: The report\r\n"+
		"Date: Thu, 05 Nov 2026 10:00:00 +0000\r\nContent-Type: application/pdf; name=\"r.pdf\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n"), "INBOX")
	h.synced()
	if !h.rows(model.FolderInbox)[0].HasAttachment {
		t.Error("no attachment")
	}
}

// A signed message's file is inside its multipart/signed: the row has it before the body is read,
// and the signature alone is none.
func TestASignedMessagesFileIsAnAttachmentBeforeItIsRead(t *testing.T) {
	t.Parallel()
	signed := func(subject, inner string) []byte {
		return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\n" +
			"Date: Thu, 05 Nov 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" +
			"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
			"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\n" +
			"-----BEGIN PGP SIGNATURE-----\r\nAAAA\r\n-----END PGP SIGNATURE-----\r\n--s--\r\n")
	}
	h := newHarness(t)
	h.imap.Deliver(signed("With a file", "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n"+
		"--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe numbers.\r\n--m\r\n"+
		"Content-Type: text/csv; name=\"data.csv\"\r\nContent-Disposition: attachment; filename=\"data.csv\"\r\n\r\n"+
		"a,b\r\n1,2\r\n--m--"), "INBOX")
	h.imap.Deliver(signed("Only text", "Content-Type: text/plain; charset=utf-8\r\n\r\nHello."), "INBOX")
	h.synced()
	got := map[string]bool{}
	for _, r := range h.rows(model.FolderInbox) {
		got[r.Subject] = r.HasAttachment
	}
	if !got["With a file"] || got["Only text"] {
		t.Errorf("attachments %v", got)
	}
}

// MovedDuringSyncTests.aMessageMovedAwayIsNotFetchedBackIntoItsOldFolder: a move made after this
// run's queue went (its change still queued) does not bring the message back where it was.
func TestAMessageMovedAwayIsNotFetchedBackIntoItsOldFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Keep me", id: "keep@example.org"}.bytes(), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	row := h.rows(model.FolderInbox)[0]
	h.enqueue(model.Move(row.ID, model.FolderArchive))
	must(t, s.withLease(ctx(), RoleQueue, func(_ context.Context, c *imap.Client) error {
		_, err := s.syncMessages(ctx(), inbox, c, false)
		return err
	}))
	if n := len(h.rows(model.FolderInbox)); n != 0 {
		t.Errorf("%d back in the Inbox", n)
	}
	got, err := h.store.Message(ctx(), row.ID)
	must(t, err)
	if got.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("in folder %d", got.Folder)
	}
}

// ServerSearchTests.searchFindsOlderMailOnTheServer
func TestASearchFindsOlderMailOnTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Zebra crossing", date: daysAgo(200), body: "stripes"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Recent", date: daysAgo(2)}.bytes(), "INBOX")
	s := h.synced()
	before, err := h.store.Search(ctx(), h.account.ID, "zebra", storeFilter(), 10)
	must(t, err)
	if len(before) != 0 {
		t.Fatal("found before asking the server")
	}
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 5)
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %d", len(found))
	}
	after, err := h.store.Search(ctx(), h.account.ID, "zebra", storeFilter(), 10)
	must(t, err)
	if got := subjects(after); !slices.Equal(got, []string{"Zebra crossing"}) {
		t.Errorf("search = %v", got)
	}
	// Asking again brings nothing twice.
	_, err = s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 5)
	must(t, err)
	if n := len(h.rows(model.FolderInbox)); n != 2 {
		t.Errorf("%d rows", n)
	}
}

// FetchInboxTests
func TestFetchInboxBringsNewInboxMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.imap.Deliver(msg{subject: "sent elsewhere", from: "jk@example.org"}.bytes(), "Sent")
	h.imap.Deliver(mail("fresh"), "INBOX")
	must(t, s.FetchInbox(ctx()))
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"fresh"}) {
		t.Errorf("inbox = %v", got)
	}
	if n := len(h.rows(model.FolderSent)); n != 0 {
		t.Errorf("%d in Sent", n)
	}
}

func TestFetchInboxFindsTheInboxWhenTheStoreHasNoFolders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("first"), "INBOX")
	must(t, h.syncer().FetchInbox(ctx()))
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"first"}) {
		t.Errorf("inbox = %v", got)
	}
}

func TestFetchInboxLeavesQueuedChangesAlone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("bin me"), "INBOX")
	s := h.synced()
	h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
	h.imap.Deliver(mail("fresh"), "INBOX")
	must(t, s.FetchInbox(ctx()))
	if n := len(h.pending()); n != 1 {
		t.Errorf("%d queued", n)
	}
	if len(h.imap.Messages("INBOX")) != 2 || len(h.imap.Messages("Trash")) != 0 {
		t.Error("the queued delete reached the server")
	}
}

// FetchInboxTests.aQueuedReadIsNotUndone: a read queued and not yet sent stays read.
func TestFetchInboxDoesNotUndoAQueuedRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferNoCondstore()
	h.imap.Deliver(mail("read it"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.SetRead(id, true))
	h.imap.Deliver(mail("fresh"), "INBOX")
	must(t, s.FetchInbox(ctx()))
	if got, _ := h.store.Message(ctx(), id); !got.IsRead {
		t.Error("the queued read was undone")
	}
}

func TestTheSyncerNeverSendsAnIDOfItsOwn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Identify(map[string]string{"name": "Dovecot"})
	h.synced()
	if n := h.imap.IDRequests(); n != 0 {
		t.Errorf("%d ID commands", n)
	}
}

// An IDLE connection the server dropped is let go: the wait after it opens a new one and sees
// the mail delivered meanwhile.
func TestADeadIdleConnectionIsReplaced(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	timers := &idleTimers{}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, IdleTimeout: time.Hour, idleTimer: timers.afterFunc})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	// The wait opens a connection of its own, which serves one wait (its sign-in, SELECT, IDLE and
	// DONE), then closes. The IDLE runs its time when the test fires its timer.
	s.Disconnect()
	h.imap.DropNextConnection(idleCommandsBeforeDrop)
	type idled struct {
		changed bool
		err     error
	}
	first := make(chan idled, 1)
	go func() {
		changed, err := s.Idle(ctx(), inbox)
		first <- idled{changed, err}
	}()
	timers.next(t, time.Hour).fire()
	if got := wait.Recv(t, "the first wait", first); got.err != nil || got.changed {
		t.Fatalf("first wait: %v, %v", got.changed, got.err)
	}
	if _, err := s.Idle(ctx(), inbox); !breaks(err) {
		t.Fatalf("the dropped connection's wait: %v", err)
	}
	go func() {
		h.imap.WaitUntilIdling()
		h.imap.Deliver(mail("after the drop"), "INBOX")
	}()
	changed, err := s.Idle(ctx(), inbox)
	if err != nil || !changed {
		t.Fatalf("the wait after the drop: %v, %v", changed, err)
	}
}

// idleCommandsBeforeDrop is one wait on a new connection: LOGIN, ENABLE, SELECT, IDLE and DONE.
const idleCommandsBeforeDrop = 5

// Mail that comes between a sync of the folder and the IDLE after it is not missed: the wait sees
// the folder changed since the sync, at once.
func TestMailBetweenASyncAndTheIdleIsSeen(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// The IDLE's own time is an hour: a wait that did not see the change at once would not end.
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, IdleTimeout: time.Hour})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	h.imap.Deliver(mail("in between"), "INBOX")
	watching, stop := context.WithCancel(ctx())
	t.Cleanup(stop)
	var changed bool
	var err error
	wait.Returns(t, "the wait, which did not see the folder changed since the sync", func() { changed, err = s.Idle(watching, inbox) })
	must(t, err)
	if !changed {
		t.Error("the wait did not see the folder changed since the sync")
	}
}

// The paperclip a list shows before the body is read is the one reading it gives, and the
// reader's parts say the same of each file.
func TestTheListsPaperclipIsTheReadersToo(t *testing.T) {
	t.Parallel()
	mixed := func(subtype string, parts ...string) string {
		out := "Content-Type: multipart/" + subtype + "; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe text.\r\n"
		for _, p := range parts {
			out += "--m\r\n" + p + "\r\n"
		}
		return out + "--m--"
	}
	signature := "Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
		"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG"
	signed := func(inner string) string {
		return "Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" + signature + "\r\n--s--"
	}
	csv := "Content-Type: text/csv; name=\"data.csv\"\r\nContent-Disposition: attachment; filename=\"data.csv\"\r\n\r\na,b"
	cases := map[string]string{
		"signed with a file":   signed(mixed("mixed", csv)),
		"signed, only text":    signed("Content-Type: text/plain\r\n\r\nHello."),
		"a pdf sent inline":    mixed("mixed", "Content-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: inline; filename=\"a.pdf\"\r\n\r\n%PDF"),
		"a picture inline":     mixed("mixed", "Content-Type: image/jpeg; name=\"p.jpg\"\r\nContent-Disposition: inline; filename=\"p.jpg\"\r\n\r\nJPG"),
		"a picture by its id":  mixed("related", "Content-Type: image/png\r\nContent-ID: <p1@example.org>\r\n\r\nPNG"),
		"a second text":        mixed("mixed", "Content-Type: text/plain; charset=utf-8\r\n\r\nThe footer."),
		"a second text inline": mixed("mixed", "Content-Type: text/plain; charset=utf-8\r\nContent-Disposition: inline\r\n\r\nMore."),
		"an invitation":        mixed("mixed", "Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR"),
		"a named calendar":     mixed("mixed", "Content-Type: text/calendar; name=\"trip.ics\"\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR"),
		"a signature file":     mixed("mixed", signature),
		"an attached message":  mixed("mixed", "Content-Type: message/rfc822\r\nContent-Disposition: inline\r\n\r\nSubject: Fwd\r\n\r\nHi."),
	}
	h := newHarness(t)
	for subject, body := range cases {
		h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: "+subject+"\r\n"+
			"Date: Thu, 05 Nov 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\n"+body+"\r\n"), "INBOX")
	}
	s := h.synced()
	c, _ := h.coordinator()
	for _, row := range h.rows(model.FolderInbox) {
		listed := row.HasAttachment
		must(t, s.FetchBody(ctx(), row.ID))
		read, _ := h.message(row.ID)
		opened, err := c.Open(ctx(), row.ID)
		must(t, err)
		parts := slices.ContainsFunc(opened.Parts, func(p Part) bool { return p.File })
		if listed != read.HasAttachment || parts != read.HasAttachment {
			t.Errorf("%s: listed %v, read %v, parts %v", row.Subject, listed, read.HasAttachment, parts)
		}
	}
}

// FetchInbox brings in the Inbox's mail as SyncFolder does (the folder list first when the store
// has none), without sending the queued changes: the server's flags then leave the messages with
// changes still queued alone (the server has not heard of them yet).
func (s *Syncer) FetchInbox(ctx context.Context) error {
	inbox, err := s.Inbox(ctx)
	if err != nil {
		return err
	}
	return s.bringIn(ctx, inbox.ID, false)
}
