// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Use JMAP turned off while the server is being asked keeps the account on IMAP: the move reads
// the setting again, not the one read before the probe.
func TestUseJMAPTurnedOffDuringTheProbeKeepsIMAP(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	var once sync.Once
	m.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		once.Do(func() { must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false)) })
		return http.DefaultTransport.RoundTrip(r)
	})}
	m.decide(c)
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account moved to %s with Use JMAP turned off during the probe", got)
	}
}

// An account added with Use JMAP off has its server asked nothing at the add.
func TestAnAccountAddedWithUseJMAPOffIsNotProbed(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	c, _ := m.coordinator()
	m.srv.ForgetRequests()
	if err := c.decideProtocol(ctx(), m.account, decideAtAdd); err != nil {
		t.Fatal(err)
	}
	if got := m.srv.Requests(); len(got) != 0 {
		t.Fatalf("the server of an account added with Use JMAP off was asked %v", got)
	}
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account comes over %s", got)
	}
}

// A JMAP server refusing for a few seconds (a 404 from its proxy while it restarts) moves nothing,
// however many syncs meet it: refusals count only when they are spread in time.
func TestABriefRefusalDoesNotMoveBack(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	m.srv.Refuse(404)
	for range 5 {
		c.RefreshAll(ctx())
	}
	c.moves.Wait()
	if got := m.via(); got != model.MailViaJMAP {
		t.Fatalf("moved back to %s on refusals seconds apart", got)
	}
}

// The move back that refusals start runs on its own: the sync that met the last refusal returns
// without waiting for it.
func TestAMoveBackDoesNotHoldTheSyncThatStartedIt(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	now := fixedNow
	var nowMu sync.Mutex
	c, _ := m.coordinator(func(cfg *CoordinatorConfig) {
		cfg.Now = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	})
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	m.srv.Refuse(404)
	// The move back waits for c.moving, held here: a sync that waited for it would never return.
	func() {
		c.moving.Lock()
		defer c.moving.Unlock()
		for range refusalsToMoveBack {
			wait.Returns(t, "the sync, which waited for the move back it started", func() { c.RefreshAll(ctx()) })
			nowMu.Lock()
			now = now.Add(refusalSpacing)
			nowMu.Unlock()
		}
	}()
	c.moves.Wait()
	if got := m.via(); got != model.MailViaIMAP {
		t.Fatalf("the account comes over %s after refusals spread in time, want imap", got)
	}
}

// A probe that told nothing (the server out of reach at the start) is tried again at the next poll.
func TestAProbeThatToldNothingIsTriedAgain(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	m.srv.Refuse(503)
	c, _ := m.coordinator()
	m.start(c)
	wait.Until(t, "the server to be asked at the start", func() bool { return slices.Contains(m.srv.Requests(), "session") })
	m.srv.Refuse(0)
	wait.Until(t, "the server to be asked again after a probe that told nothing", func() bool {
		if m.via() == model.MailViaJMAP {
			return true
		}
		c.pokePoll()
		return false
	})
}

// A probe whose sign-in the server refused is not asked again at each poll: a refused password
// sent every poll could have the address banned (fail2ban), IMAP with it.
func TestAProbeWhoseSignInWasRefusedIsNotRepeatedAtEachPoll(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	m.srv.Refuse(http.StatusUnauthorized)
	c, _ := m.coordinator()
	decided := &passes{}
	c.afterDecide = func() { decided.ended("") }
	m.start(c)
	wait.Until(t, "the start's decision", func() bool { return decided.count() == 1 })
	if !slices.Contains(m.srv.Requests(), "session") {
		t.Fatal("the server was never asked at the start")
	}
	m.srv.ForgetRequests()
	// Each poll's decision asks what it asks before the next poll.
	for i := range 5 {
		c.pokePoll()
		wait.Until(t, "the poll's decision", func() bool { return decided.count() == 2+i })
	}
	if got := m.srv.Requests(); slices.Contains(got, "session") {
		t.Fatalf("a refused sign-in was sent again at the polls: %v", got)
	}
}

// A server whose API moved (its session names another url, the old one answering 404) has its
// session read again: the 404 of the old url is no refusal of JMAP, and nothing moves.
func TestAMovedAPIIsReadAgainNotARefusal(t *testing.T) {
	t.Parallel()
	j := newJMAPMail(t)
	j.deliver("Inbox", mail("first"))
	now := fixedNow
	c, _ := j.coordinator(func(cfg *CoordinatorConfig) { cfg.Now = func() time.Time { return now } })
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	must(t, c.LastError(j.account.ID))
	j.srv.MoveAPI()
	for range refusalsToMoveBack + 1 {
		c.RefreshAll(ctx())
		c.moves.Wait()
		now = now.Add(refusalSpacing)
	}
	a, err := j.store.Account(ctx(), j.account.ID)
	must(t, err)
	if a.MailVia != model.MailViaJMAP {
		t.Fatalf("an API that moved moved the account to %s", a.MailVia)
	}
	must(t, c.LastError(j.account.ID))
}

// Back over IMAP, every message has its id across folders in IMAP's form, the ones that came over
// JMAP too: one mail is one mail to the copies, threads and shared bodies.
func TestMoveBackGivesEveryMessageIMAPsEmailID(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.imap.OfferObjectID()
	raw := msg{subject: "hello", id: "a@example.org"}.bytes()
	uid := m.imap.Deliver(raw, "INBOX")
	m.srv.DeliverAs("M"+strconv.FormatUint(m.imap.EmailID("INBOX", uid), 16), "Inbox", raw, daysAgo(2))
	c, _ := m.coordinator()
	m.imapSynced(c)
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	later := msg{subject: "over jmap", id: "b@example.org"}.bytes()
	uid = m.imap.Deliver(later, "INBOX")
	m.srv.DeliverAs("M"+strconv.FormatUint(m.imap.EmailID("INBOX", uid), 16), "Inbox", later, daysAgo(1))
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	held, err := m.store.HeldCandidates(ctx(), m.folder(model.FolderInbox).ID, 100)
	must(t, err)
	if len(held) != 2 {
		t.Fatalf("%d held in the Inbox over IMAP again", len(held))
	}
	for _, h := range held {
		if !strings.HasPrefix(h.EmailID, "oid:") {
			t.Errorf("message %d has the email id %q over IMAP again", h.ID, h.EmailID)
		}
	}
}

// A move back to IMAP cut short after the account was kept on IMAP, before its folders took IMAP's
// paths, resumes at the next sync with nothing lost: the folders keep their ids and favourites, the
// messages their rows.
func TestAnInterruptedMoveBackResumesWithoutLoss(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.imap.AddFolder("Projects", "")
	m.srv.AddMailbox("Projects", "")
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(2), "")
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
	must(t, m.store.SetFavorite(ctx(), projects.ID, true))
	inbox := m.folder(model.FolderInbox)
	hello := m.row(model.FolderInbox, "hello")
	c.Stop()

	// The move kept the account on IMAP, and the engine stopped before anything more.
	must(t, m.store.ChangeAccount(ctx(), m.account.ID, func(a model.Account) (model.Account, error) {
		a.MailVia = model.MailViaIMAP
		return a, nil
	}))
	again, _ := m.coordinator()
	again.RefreshAll(ctx())
	must(t, again.LastError(m.account.ID))
	if got := m.folder(model.FolderInbox); got.ID != inbox.ID {
		t.Fatalf("the Inbox is %d after the move resumed, was %d", got.ID, inbox.ID)
	}
	if got := m.row(model.FolderInbox, "hello"); got.ID != hello.ID {
		t.Fatalf("hello is row %d after the move resumed, was %d", got.ID, hello.ID)
	}
	after := m.folderAt("Projects")
	if after.ID != projects.ID || !after.IsFavorite {
		t.Fatalf("Projects is %d (favourite %v) after the move resumed, was %d and a favourite", after.ID, after.IsFavorite, projects.ID)
	}
	if got := subjects(m.rowsIn(after.ID)); !slices.Equal(got, []string{"plan"}) {
		t.Fatalf("Projects holds %v after the move resumed", got)
	}
}
