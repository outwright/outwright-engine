// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/store"
)

// TestAMailboxMovesBetweenProtocols is one account whose server offers IMAP and JMAP: it moves to
// JMAP only on a confirmed session, keeps its folders, rows and bodies across the move (a big
// folder matched whole, a change waiting for its match), stays through timeouts, goes back after
// refusals spread in time, and a Gmail account is never asked.
func TestAMailboxMovesBetweenProtocols(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.imap.AddFolder("Projects", "")
	m.srv.AddMailbox("Projects", "")
	subjects := m.tenInBoth()
	// A mail with no Message-ID is told by the id the server gives it in both protocols.
	m.imap.OfferObjectID()
	raw := msg{subject: "by id"}.bytes()
	uid := m.imap.Deliver(raw, "INBOX")
	byID := "M" + strconv.FormatUint(m.imap.EmailID("INBOX", uid), 16)
	m.srv.DeliverAs(byID, "Inbox", raw, daysAgo(1))
	m.imap.Deliver(msg{subject: "gone", id: "gone@example.org"}.bytes(), "INBOX")
	m.srv.DeliverAt("Inbox", msg{subject: "only over jmap", id: "fresh@example.org"}.bytes(), daysAgo(2))
	now := fixedNow
	c, r := m.coordinator(bigWindow(3), func(cfg *CoordinatorConfig) { cfg.Now = func() time.Time { return now } })
	m.imapSynced(c)
	before := map[string]model.MessageID{}
	for _, s := range append(slices.Clone(subjects), "by id") {
		before[s] = m.row(model.FolderInbox, s).ID
	}
	folders := map[model.FolderKind]model.FolderID{}
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderDrafts, model.FolderTrash} {
		folders[kind] = m.folder(kind).ID
	}
	projects := m.folderAt("Projects")
	must(t, m.store.SetFavorite(ctx(), projects.ID, true))
	held := m.row(model.FolderInbox, "by id")
	s, _ := c.Syncer(m.account.ID)
	must(t, s.FetchBody(ctx(), held.ID))
	must(t, m.store.MarkOpened(ctx(), []model.MessageID{held.ID}, fixedNow))

	// 1. A session never read moves nothing; once confirmed, a session and an Email/get come first.
	m.srv.Refuse(503)
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatalf("moved to %s without a session", m.via())
	}
	m.srv.Refuse(0)
	m.srv.ForgetRequests()
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatalf("the account comes over %s once the server answered", m.via())
	}
	asked := m.srv.Requests()
	if session, get := slices.Index(asked, "session"), slices.Index(asked, "Email/get"); session < 0 || get < session {
		t.Fatalf("a session and an Email/get come first; asked %v", asked)
	}
	if now, _ := c.Syncer(m.account.ID); now.Account().MailVia != model.MailViaJMAP {
		t.Fatalf("the syncer is %s's", now.Account().MailVia)
	}

	// 2. Folders keep their ids and favourites; a big folder is matched whole, round after round;
	// rows keep their bodies and opened marks; mail gone from the server goes, new mail comes; the
	// change waiting on a message not yet matched reaches the server.
	for range 6 {
		c.RefreshAll(ctx())
		must(t, c.LastError(m.account.ID))
	}
	for kind, id := range folders {
		if got := m.folder(kind).ID; got != id {
			t.Errorf("the %s folder is %d after the move, was %d", kind, got, id)
		}
	}
	if after := m.folderAt("Projects"); after.ID != projects.ID || !after.IsFavorite {
		t.Errorf("Projects is %d (favourite %v) after the move", after.ID, after.IsFavorite)
	}
	for s, id := range before {
		row := m.row(model.FolderInbox, s)
		if row.ID != id {
			t.Errorf("%s is row %d, was %d", s, row.ID, id)
		}
		if _, _, ok, err := m.store.JMAPIDOf(ctx(), row.ID); err != nil || !ok {
			t.Errorf("%s has no Email id (%v)", s, err)
		}
	}
	if got, _, ok, err := m.store.JMAPIDOf(ctx(), held.ID); err != nil || !ok || got != byID {
		t.Errorf("the mail with no Message-ID has Email id %q (%v, %v), want %q", got, ok, err, byID)
	}
	if !m.row(model.FolderInbox, "by id").HasBody {
		t.Error("the body held was dropped by the move")
	}
	if got := subjects2(m.rows(model.FolderInbox)); slices.Contains(got, "gone") || !slices.Contains(got, "only over jmap") {
		t.Errorf("the Inbox after the move holds %v", got)
	}

	// 3. A server busy, timing out or unreachable, many syncs in a row, moves nothing.
	for _, status := range []int{503, 504, 503, 504, 429} {
		m.srv.Refuse(status)
		c.RefreshAll(ctx())
		notes := r.syncNotes()
		if len(notes) == 0 || notes[len(notes)-1] != AreaMail+":jmap.status."+strconv.Itoa(status) {
			t.Fatalf("a %d failed no sync: %v", status, notes)
		}
	}
	m.srv.Refuse(0)
	if m.via() != model.MailViaJMAP {
		t.Fatalf("moved to %s on failures that are no refusal", m.via())
	}

	// 4. Going back keeps every row, those from IMAP and those that came over JMAP, with their uids.
	m.imap.Deliver(msg{subject: "later over imap", id: "later@example.org"}.bytes(), "INBOX")
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false))
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatal("never moved back to IMAP")
	}
	c.RefreshAll(ctx())
	must(t, c.LastError(m.account.ID))
	for s, id := range before {
		if got := m.row(model.FolderInbox, s); got.ID != id {
			t.Errorf("%s is row %d over IMAP again, was %d", s, got.ID, id)
		}
	}
	if !m.row(model.FolderInbox, "by id").HasBody {
		t.Error("the body was lost on the way back")
	}

	// 5. Refusals count only spread in time: three in a row move the account back to IMAP.
	must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, true))
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP the second time")
	}
	m.srv.Refuse(404)
	c.RefreshAll(ctx())
	c.RefreshAll(ctx())
	c.moves.Wait()
	if m.via() != model.MailViaJMAP {
		t.Fatal("a brief refusal moved the account back")
	}
	for i := range 3 {
		c.RefreshAll(ctx())
		c.moves.Wait()
		now = now.Add(refusalSpacing)
		if i < 2 && m.via() != model.MailViaJMAP {
			t.Fatalf("moved back to %s after %d refusals", m.via(), i+1)
		}
	}
	if m.via() != model.MailViaIMAP {
		t.Fatalf("the account comes over %s after three refusals in a row", m.via())
	}

	// 6. A Gmail account is never asked.
	g := newMoving(t)
	g.accounts.Providers = accounts.NewRegistry(accounts.Standard{}, gmail.Provider{IMAP: g.account.IMAP, SMTP: g.account.SMTP})
	g.account.Provider = gmail.ID
	must(t, g.store.SaveAccount(ctx(), g.account))
	g.imap.Deliver(mail("hello"), "INBOX")
	gc, _ := g.coordinator()
	g.imapSynced(gc)
	g.decide(gc)
	if got := g.srv.Requests(); len(got) != 0 || g.via() != model.MailViaIMAP {
		t.Errorf("a Gmail account's server was asked %v, comes over %s", got, g.via())
	}

	aChangeOnAnUnmatchedMessageWaits(t)

	// 7. A folder too large to renumber on the move back holds up nothing else.
	l := newMoving(t)
	l.imap.AddFolder("Projects", "")
	l.srv.AddMailbox("Projects", "")
	for i := range 5 {
		l.both("INBOX", "Inbox", msg{subject: "inbox " + strconv.Itoa(i), id: "i" + strconv.Itoa(i) + "@example.org"}.bytes(), daysAgo(2), "")
	}
	l.both("Projects", "Projects", msg{subject: "plan", id: "p@example.org"}.bytes(), daysAgo(1), "")
	lc, _ := l.coordinator(func(cfg *CoordinatorConfig) {
		cfg.shape = func(c *Config) { c.renumberPage, c.maxRenumberPages = 2, 1 }
	})
	l.imapSynced(lc)
	must(t, l.store.SetFolderSyncMode(ctx(), l.folderAt("Projects").ID, store.ModeKept))
	l.imapSynced(lc)
	l.decide(lc)
	lc.RefreshAll(ctx())
	must(t, l.accounts.SetUseJMAP(ctx(), l.account.ID, false))
	// The Inbox, of more than a page of the renumbering, is reported and not renumbered; what it holds is kept.
	if err := lc.DecideProtocols(ctx()); err == nil {
		t.Fatal("a folder too large to renumber was renumbered")
	}
	l.enqueue(model.SetRead(l.rowsIn(l.folderAt("Projects").ID)[0].ID, true))
	ls, _ := lc.Syncer(l.account.ID)
	if err := ls.(*Syncer).RunActions(ctx()); err != nil {
		t.Fatalf("the owner's change waited for the Inbox too large to renumber: %v", err)
	}
	if !slices.ContainsFunc(l.imap.Messages("Projects"), func(x imapserver.Message) bool { return slices.Contains(x.Flags, `\Seen`) }) || len(l.rows(model.FolderInbox)) != 5 {
		t.Error("the mark-read in Projects did not reach the server, or the large folder lost mail")
	}
}

// A change queued on a message not matched to its Email yet waits for the match, never taken as
// done without reaching the server.
func aChangeOnAnUnmatchedMessageWaits(t *testing.T) {
	m := newMoving(t)
	subjects := m.tenInBoth()
	c, _ := m.coordinator(bigWindow(3))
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
	if e, _ := m.email(id); !slices.Contains(e.Keywords, "$seen") || len(m.pending()) != 0 {
		t.Fatalf("the read mark did not reach the server (%v), %d queued", e.Keywords, len(m.pending()))
	}
}

func subjects2(rows []model.MessageRow) []string { return subjects(rows) }

// TestTheProbeForJMAP is when the server is asked whether it offers JMAP: not when the owner turned
// it off (not even during the probe), tried again after a probe that told nothing, and not sent a
// refused password again at every poll.
func TestTheProbeForJMAP(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	// Use JMAP turned off while the server is being asked keeps the account on IMAP.
	var once sync.Once
	m.accounts.JMAPHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		once.Do(func() { must(t, m.accounts.SetUseJMAP(ctx(), m.account.ID, false)) })
		return http.DefaultTransport.RoundTrip(r)
	})}
	m.decide(c)
	if m.via() != model.MailViaIMAP {
		t.Fatalf("the account moved to %s with Use JMAP turned off during the probe", m.via())
	}
	// An account added with Use JMAP off has its server asked nothing at the add.
	m.srv.ForgetRequests()
	if err := c.decideProtocol(ctx(), m.account, decideAtAdd); err != nil || len(m.srv.Requests()) != 0 {
		t.Fatalf("an account added with Use JMAP off: %v, asked %v", err, m.srv.Requests())
	}
	// A probe that told nothing is tried again; one whose sign-in was refused is not repeated.
	p := newMoving(t)
	p.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	p.srv.Refuse(503)
	pc, _ := p.coordinator()
	p.start(pc)
	wait.Until(t, "the server to be asked at the start", func() bool { return slices.Contains(p.srv.Requests(), "session") })
	p.srv.Refuse(0)
	wait.Until(t, "the server to be asked again after a probe that told nothing", func() bool {
		if p.via() == model.MailViaJMAP {
			return true
		}
		pc.pokePoll()
		return false
	})
	r := newMoving(t)
	r.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	r.srv.Refuse(http.StatusUnauthorized)
	rc, _ := r.coordinator()
	decided := &passes{}
	rc.afterDecide = func() { decided.ended("") }
	r.start(rc)
	wait.Until(t, "the start's decision", func() bool { return decided.count() == 1 })
	r.srv.ForgetRequests()
	for i := range 3 {
		rc.pokePoll()
		wait.Until(t, "the poll's decision", func() bool { return decided.count() == 2+i })
	}
	if slices.Contains(r.srv.Requests(), "session") {
		t.Errorf("a refused sign-in was sent again at the polls: %v", r.srv.Requests())
	}
}
