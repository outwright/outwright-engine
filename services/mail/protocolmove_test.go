// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/store"
)

// moving is the harness's account over IMAP beside a JMAP fake that takes its password: the same
// server offering both protocols, its mail delivered to both by the test (both).
type moving struct {
	*harness
	srv *jmapserver.Server
}

func newMoving(t *testing.T) *moving {
	t.Helper()
	h := newHarness(t)
	srv := jmapserver.New(t)
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	h.accounts.JMAPHost = func(model.Account) string { return srv.URL() }
	return &moving{harness: h, srv: srv}
}

// both delivers the message to the IMAP folder and the JMAP mailbox, received when its Date says;
// its Email id. A non-empty id is the Email id it gets (the IMAP side's EMAILID).
func (m *moving) both(path, mailbox string, raw []byte, at time.Time, id string) string {
	m.imap.Deliver(raw, path)
	if id != "" {
		return m.srv.DeliverAs(id, mailbox, raw, at)
	}
	return m.srv.DeliverAt(mailbox, raw, at)
}

// row is the folder's row of the subject.
func (m *moving) row(kind model.FolderKind, subject string) model.MessageRow {
	m.t.Helper()
	for _, r := range m.rows(kind) {
		if r.Subject == subject {
			return r
		}
	}
	m.t.Fatalf("no %q in %s", subject, kind)
	return model.MessageRow{}
}

// via is how the account's mail comes now, as the store keeps it.
func (m *moving) via() model.MailVia {
	m.t.Helper()
	a, err := m.store.Account(ctx(), m.account.ID)
	must(m.t, err)
	return a.MailVia
}

// decide is the coordinator's decision of the account's protocol, as at a start.
func (m *moving) decide(c *Coordinator) {
	m.t.Helper()
	must(m.t, c.DecideProtocols(ctx()))
}

// imapSynced brings every folder in over IMAP through the coordinator, keeping them up to date.
func (m *moving) imapSynced(c *Coordinator) {
	m.t.Helper()
	c.RefreshAll(ctx())
	must(m.t, c.LastError(m.account.ID))
}

func TestMovesToJMAPOnlyAfterConfirmedSession(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)

	// The server answers nothing (a session never read): the account stays where it is.
	m.srv.Refuse(503)
	m.decide(c)
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("moved to %s without a session", got)
	}
	m.srv.Refuse(0)
	m.srv.ForgetRequests()
	m.decide(c)
	if got := m.via(); got != model.MailViaJMAP {
		t.Fatalf("the account comes over %s, want jmap once the server answered", got)
	}
	asked := m.srv.Requests()
	session, get := slices.Index(asked, "session"), slices.Index(asked, "Email/get")
	if session < 0 || get < 0 || get < session {
		t.Fatalf("a session and an Email/get come before the move; asked %v", asked)
	}
	if _, ok := c.Syncer(m.account.ID); !ok {
		t.Fatal("no syncer after the move")
	}
	if s, _ := c.Syncer(m.account.ID); s.Account().MailVia != model.MailViaJMAP {
		t.Fatalf("the syncer is %s's", s.Account().MailVia)
	}
}

func TestStaysOnJMAPThroughTimeouts(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	// A server that is busy, times out at its gateway or cannot be reached, many syncs in a row.
	for _, status := range []int{503, 504, 503, 504, 429} {
		m.srv.Refuse(status)
		c.RefreshAll(ctx())
		if c.LastError(m.account.ID) == nil {
			t.Fatalf("a %d failed no sync", status)
		}
	}
	m.srv.Refuse(0)
	m.accounts.ForgetJMAP(m.account.ID)
	m.accounts.JMAPHost = func(model.Account) string { return "127.0.0.1:1" }
	for range 4 {
		c.RefreshAll(ctx())
	}
	if got := m.via(); got != model.MailViaJMAP {
		t.Fatalf("moved to %s on failures that are no refusal", got)
	}
}

func TestMovesBackAfterRepeatedRefusal(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	// Refusals count only spread in time: each sync is refusalSpacing after the last.
	now := fixedNow
	c, _ := m.coordinator(func(cfg *CoordinatorConfig) { cfg.Now = func() time.Time { return now } })
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	m.srv.Refuse(404)
	for i := range 2 {
		c.RefreshAll(ctx())
		c.moves.Wait()
		now = now.Add(refusalSpacing)
		if got := m.via(); got != model.MailViaJMAP {
			t.Fatalf("moved back to %s after %d refusals", got, i+1)
		}
	}
	c.RefreshAll(ctx())
	c.moves.Wait()
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account comes over %s after three refusals in a row, want imap", got)
	}
	// Over IMAP again, its mail is there.
	m.imap.Deliver(msg{subject: "later", id: "b@example.org"}.bytes(), "INBOX")
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	if got := subjects(m.rows(model.FolderInbox)); !slices.Contains(got, "later") || !slices.Contains(got, "hello") {
		t.Fatalf("the Inbox over IMAP again holds %v", got)
	}
	// The next decision does not move it back on the old answer: only a session read again does.
	if offered, err := m.accounts.JMAPOffered(ctx(), m.account.ID); err != nil || offered {
		t.Fatalf("JMAP still taken as offered (%v, %v)", offered, err)
	}
}

func TestMoveKeepsFolderIdsAndFavourites(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.imap.AddFolder("Projects", "")
	m.srv.AddMailbox("Projects", "")
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	before := map[string]model.FolderID{}
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash} {
		before[string(kind)] = m.folder(kind).ID
	}
	projects := m.folderAt("Projects")
	must(t, m.store.SetFavorite(ctx(), projects.ID, true))

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	for kind, id := range before {
		if got := m.folder(model.FolderKind(kind)).ID; got != id {
			t.Errorf("the %s folder is %d after the move, was %d", kind, got, id)
		}
	}
	after := m.folderAt("Projects")
	if after.ID != projects.ID || !after.IsFavorite {
		t.Fatalf("Projects is %d (favourite %v) after the move, was %d and a favourite", after.ID, after.IsFavorite, projects.ID)
	}
}

func TestMoveKeepsMessageIdsAndBodies(t *testing.T) {
	t.Parallel()
	t.Run("by email id", func(t *testing.T) {
		m := newMoving(t)
		m.imap.OfferObjectID()
		// No Message-ID: only the id the server gives the mail in both protocols tells it.
		raw := msg{subject: "by id"}.bytes()
		uid := m.imap.Deliver(raw, "INBOX")
		emailID := "M" + strconv.FormatUint(m.imap.EmailID("INBOX", uid), 16)
		m.srv.DeliverAs(emailID, "Inbox", raw, daysAgo(1))
		m.keepsAcrossTheMove(t, "by id", emailID)
	})
	t.Run("by Message-ID", func(t *testing.T) {
		m := newMoving(t)
		raw := msg{subject: "by header", id: "h@example.org"}.bytes()
		emailID := m.both("INBOX", "Inbox", raw, daysAgo(1), "")
		// Another with the same Message-ID but another size is not it.
		m.srv.DeliverAt("Inbox", msg{subject: "by header", id: "h@example.org", body: "Something else entirely"}.bytes(), daysAgo(1))
		m.keepsAcrossTheMove(t, "by header", emailID)
	})
}

// keepsAcrossTheMove syncs the Inbox over IMAP, holds the subject's body and marks it opened, moves
// the account to JMAP, and checks the row is the same with its body, opened mark and the Email id.
func (m *moving) keepsAcrossTheMove(t *testing.T, subject, emailID string) {
	t.Helper()
	gone := msg{subject: "gone", id: "gone@example.org"}.bytes()
	m.imap.Deliver(gone, "INBOX")
	fresh := msg{subject: "only over jmap", id: "fresh@example.org"}.bytes()
	m.srv.DeliverAt("Inbox", fresh, daysAgo(2))
	c, _ := m.coordinator()
	m.imapSynced(c)
	row := m.row(model.FolderInbox, subject)
	s, _ := c.Syncer(m.account.ID)
	must(t, s.FetchBody(ctx(), row.ID))
	must(t, m.store.MarkOpened(ctx(), []model.MessageID{row.ID}, fixedNow))

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	after := m.row(model.FolderInbox, subject)
	if after.ID != row.ID {
		t.Fatalf("the message is row %d after the move, was %d", after.ID, row.ID)
	}
	if !after.HasBody {
		t.Fatal("the body held was dropped by the move")
	}
	if got, _, ok, err := m.store.JMAPIDOf(ctx(), row.ID); err != nil || !ok || got != emailID {
		t.Fatalf("the row's Email id is %q (%v, %v), want %q", got, ok, err, emailID)
	}
	// Every body not opened since fixedNow may go: the one opened then stays, its mark kept.
	rule := store.DropRule{Before: fixedNow.Add(time.Hour), Now: fixedNow, Accounts: []model.AccountID{m.account.ID}, Spared: fixedNow}
	for range 20 {
		_, dropped, err := m.store.DropOldestBody(ctx(), rule)
		must(t, err)
		if !dropped {
			break
		}
	}
	if !m.row(model.FolderInbox, subject).HasBody {
		t.Fatal("the opened mark was lost: the body was dropped as one never opened")
	}
	got := subjects(m.rows(model.FolderInbox))
	if slices.Contains(got, "gone") || !slices.Contains(got, "only over jmap") {
		t.Fatalf("the Inbox after the move holds %v", got)
	}
	if n := countOf(got, subject); subject == "by id" && n != 1 {
		t.Fatalf("%q is held %d times", subject, n)
	}
}

func countOf(list []string, s string) int {
	n := 0
	for _, v := range list {
		if v == s {
			n++
		}
	}
	return n
}

func TestMoveSendsQueueFirst(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	row := m.row(model.FolderInbox, "hello")
	m.enqueue(model.SetRead(row.ID, true))
	m.srv.ForgetRequests()

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	if !slices.Contains(m.imap.Messages("INBOX")[0].Flags, `\Seen`) {
		t.Fatal("the change queued did not reach the server over IMAP, the protocol it was queued under")
	}
	if n := count(m.srv.Requests(), "Email/set"); n != 0 {
		t.Fatalf("the change was sent again over JMAP (%d Email/set)", n)
	}
	if p := m.pending(); len(p) != 0 {
		t.Fatalf("%d changes still queued", len(p))
	}
}

func TestMoveTranslatesQueueWhenOldGone(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	readID := m.both("INBOX", "Inbox", msg{subject: "read me", id: "r@example.org"}.bytes(), daysAgo(1), "")
	movedID := m.both("INBOX", "Inbox", msg{subject: "bin me", id: "b@example.org"}.bytes(), daysAgo(2), "")
	// Deleted for good from Trash: its row goes here at once, so only what the change carries finds
	// its Email.
	goneID := m.both("Trash", "Trash", msg{subject: "gone for good", id: "g@example.org"}.bytes(), daysAgo(3), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	s, _ := c.Syncer(m.account.ID)
	must(t, s.SyncFolder(ctx(), m.folder(model.FolderTrash).ID))
	m.enqueue(model.SetRead(m.row(model.FolderInbox, "read me").ID, true))
	m.enqueue(model.Move(m.row(model.FolderInbox, "bin me").ID, model.FolderTrash))
	m.enqueue(model.Delete(m.row(model.FolderTrash, "gone for good").ID))
	// IMAP is gone: the changes go over JMAP, translated through the match.
	m.imap.Stop()

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	read, ok := m.email(readID)
	if !ok || !slices.Contains(read.Keywords, "$seen") {
		t.Fatalf("the read mark did not reach the server over JMAP: %+v", read)
	}
	moved, ok := m.email(movedID)
	if !ok || !slices.Equal(moved.MailboxIDs, []string{m.srv.MailboxID("Trash")}) {
		t.Fatalf("the move did not reach the server over JMAP: %+v", moved)
	}
	if gone, ok := m.email(goneID); ok {
		t.Fatalf("the delete for good did not reach the server over JMAP: still in %v", gone.MailboxIDs)
	}
	if p := m.pending(); len(p) != 0 {
		t.Fatalf("%d changes still queued", len(p))
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	if got := subjects(m.rows(model.FolderInbox)); !slices.Equal(got, []string{"read me"}) {
		t.Fatalf("the Inbox holds %v after the move", got)
	}
	if got := subjects(m.rows(model.FolderTrash)); !slices.Equal(got, []string{"bin me"}) {
		t.Fatalf("Trash holds %v after the move", got)
	}
}

// email is the JMAP fake's email of the id.
func (m *moving) email(id string) (jmapserver.Email, bool) {
	for _, e := range m.srv.Emails() {
		if e.ID == id {
			return e, true
		}
	}
	return jmapserver.Email{}, false
}

func TestUseJMAPOffKeepsIMAP(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account comes over %s with Use JMAP off", got)
	}
	if offered, err := m.accounts.JMAPOffered(ctx(), m.account.ID); err != nil || !offered {
		t.Fatalf("the server's offer is not known (%v, %v): Use JMAP would not be shown", offered, err)
	}
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, true))
	m.decide(c)
	if got := m.via(); got != model.MailViaJMAP {
		t.Fatalf("the account comes over %s with Use JMAP on again", got)
	}
	row := m.row(model.FolderInbox, "hello")
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account comes over %s with Use JMAP turned off", got)
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	if got := m.folder(model.FolderInbox); got.ID != row.Folder {
		t.Fatalf("the Inbox is %d over IMAP again, was %d", got.ID, row.Folder)
	}
	if got := subjects(m.rows(model.FolderInbox)); !slices.Equal(got, []string{"hello"}) {
		t.Fatalf("the Inbox holds %v over IMAP again", got)
	}
}

func TestGmailNeverProbed(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.accounts.Providers = accounts.NewRegistry(accounts.Standard{}, gmail.Provider{IMAP: m.account.IMAP, SMTP: m.account.SMTP})
	m.account.Provider = gmail.ID
	must(t, m.store.SaveAccount(ctx(), m.account))
	m.imap.Deliver(mail("hello"), "INBOX")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if got := m.srv.Requests(); len(got) != 0 {
		t.Fatalf("a Gmail account's server was asked %v", got)
	}
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("a Gmail account comes over %s", got)
	}
}

// TestJMAPPushAsksForChanges: a push for a JMAP account (the notification extension's refresh, on
// an engine whose sync is paused) has the JMAP syncer ask what changed.
func TestJMAPPushAsksForChanges(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", mail("first"))
	c, _ := j.coordinator()
	must(t, c.StartPaused(ctx()))
	if _, err := c.RefreshInbox(ctx(), j.account.ID, time.Now().Add(wait.Limit)); err != nil {
		t.Fatal(err)
	}
	j.deliver("Inbox", mail("pushed"))
	j.srv.ForgetRequests()
	if _, err := c.RefreshInbox(ctx(), j.account.ID, time.Now().Add(wait.Limit)); err != nil {
		t.Fatal(err)
	}
	if count(j.srv.Requests(), "Email/changes") == 0 {
		t.Fatalf("the push asked %v, no Email/changes", j.srv.Requests())
	}
	if got := subjects(j.rows(model.FolderInbox)); !slices.Contains(got, "pushed") {
		t.Fatalf("the Inbox holds %v after the push", got)
	}
}

// TestMoveBackKeepsMessageIdsAndBodies: an account going back to IMAP keeps its messages' rows,
// those it had from IMAP and those that came over JMAP, matched to the server's uids, with their
// bodies; one the server no longer has goes.
func TestMoveBackKeepsMessageIdsAndBodies(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(3), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	m.both("INBOX", "Inbox", msg{subject: "over jmap", id: "b@example.org"}.bytes(), daysAgo(2), "")
	m.srv.DeliverAt("Inbox", msg{subject: "gone from imap", id: "c@example.org"}.bytes(), daysAgo(1))
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	hello, overJMAP := m.row(model.FolderInbox, "hello"), m.row(model.FolderInbox, "over jmap")
	s, _ := c.Syncer(m.account.ID)
	must(t, s.FetchBody(ctx(), overJMAP.ID))

	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	if got := subjects(m.rows(model.FolderInbox)); !slices.Equal(got, []string{"hello", "over jmap"}) {
		t.Fatalf("the Inbox over IMAP again holds %v", got)
	}
	if got := m.row(model.FolderInbox, "hello"); got.ID != hello.ID {
		t.Fatalf("hello is row %d over IMAP again, was %d", got.ID, hello.ID)
	}
	got := m.row(model.FolderInbox, "over jmap")
	if got.ID != overJMAP.ID || !got.HasBody {
		t.Fatalf("the mail that came over JMAP is row %d (body %v), was %d with its body", got.ID, got.HasBody, overJMAP.ID)
	}
	if got.UID != m.imap.Messages("INBOX")[1].UID {
		t.Fatalf("the row's uid is %d, the server's %d", got.UID, m.imap.Messages("INBOX")[1].UID)
	}
}

// A delete for good queued over JMAP that JMAP never took (it went away) reaches the server over
// IMAP after the move back: its row went at once, so the Message-ID it was queued with finds it.
func TestMoveBackTranslatesADeleteForGood(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	m.both("Trash", "Trash", msg{subject: "gone for good", id: "g@example.org"}.bytes(), daysAgo(3), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	s, _ := c.Syncer(m.account.ID)
	must(t, s.SyncFolder(ctx(), m.folder(model.FolderTrash).ID))
	m.srv.Refuse(503)
	m.enqueue(model.Delete(m.row(model.FolderTrash, "gone for good").ID))

	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	back, _ := c.Syncer(m.account.ID)
	must(t, back.RunActions(ctx()))
	if got := texts(m.imap.Messages("Trash")); len(got) != 0 {
		t.Fatalf("Trash on the server still holds %d after the delete for good", len(got))
	}
	if p := m.pending(); len(p) != 0 {
		t.Fatalf("%d changes still queued", len(p))
	}
}

// A move queued under IMAP whose message the server no longer has in its folder (another client
// deleted it) is done once the move to JMAP has matched that folder through: it does not wait for
// ever, its row waiting in the destination goes, and the folder is brought in step by its changes
// again.
func TestAQueuedMoveWhoseMessageIsGoneIsSettledAfterTheMatch(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	// Only over IMAP: the server lost it before JMAP was asked.
	m.imap.Deliver(msg{subject: "bin me", id: "b@example.org"}.bytes(), "INBOX")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.enqueue(model.Move(m.row(model.FolderInbox, "bin me").ID, model.FolderTrash))
	m.imap.Stop()

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	c.RefreshAll(ctx())
	s, _ := c.Syncer(m.account.ID)
	must(t, s.RunActions(ctx()))
	if p := m.pending(); len(p) != 0 {
		t.Fatalf("%d changes still queued", len(p))
	}
	if got := subjects(m.rows(model.FolderTrash)); slices.Contains(got, "bin me") {
		t.Fatalf("Trash holds %v: the row of a message the server no longer has stayed", got)
	}
	m.srv.ForgetRequests()
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	if n := count(m.srv.Requests(), "Email/query"); n != 0 {
		t.Fatalf("the Inbox is still brought in by its window (%d Email/query): %v", n, m.srv.Requests())
	}
}

// A row held over IMAP from before sizes were kept (size 0) takes the Email's size when the move
// to JMAP matches it, so what goes by a message's size (fetching ahead, the text first) knows it.
func TestMoveGivesARowWithoutASizeTheEmailsSize(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	raw := msg{subject: "sizeless", id: "s@example.org"}.bytes()
	m.both("INBOX", "Inbox", raw, daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	row := m.row(model.FolderInbox, "sizeless")
	m.forgetSize(row.ID)

	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	after := m.row(model.FolderInbox, "sizeless")
	if after.ID != row.ID {
		t.Fatalf("the message is row %d after the move, was %d", after.ID, row.ID)
	}
	if after.Size != len(raw) {
		t.Fatalf("the row's size after the move is %d, want the Email's %d", after.Size, len(raw))
	}
}
