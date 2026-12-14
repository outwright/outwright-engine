// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// RowBuilderInvitationTests: which calendar parts a message's structure names make it an
// invitation before its body is read.

func TestACalendarPartThatInvitesOrNamesNoMethodMakesAnInvitation(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"REQUEST", " cancel ", ""} {
		if !mayBeInvitation([]calendarPart{{Method: method}}) {
			t.Errorf("%q is no invitation", method)
		}
	}
}

func TestAPublishedCalendarOrNoCalendarPartIsNoInvitation(t *testing.T) {
	t.Parallel()
	if mayBeInvitation([]calendarPart{{Method: "PUBLISH"}}) {
		t.Error("PUBLISH is an invitation")
	}
	if mayBeInvitation(nil) {
		t.Error("no part is an invitation")
	}
}

// invitationMail is a message with a calendar part, as iMIP sends it.
func invitationMail(subject string) []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: " + subject,
		"Date: Thu, 05 Nov 2026 10:00:00 +0000", "MIME-Version: 1.0", `Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "",
		"BEGIN:VCALENDAR", "VERSION:2.0", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:a@example.org", "END:VEVENT", "END:VCALENDAR",
		"--b1--", ""}
	return beyondSample([]byte(strings.Join(lines, "\r\n")))
}

func TestTheInboxsNewInvitationsGetTheirBodyAndOtherMailDoesNot(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
	h.imap.Deliver(mail("Plain"), "INBOX")
	h.imap.AddFolder("Archive", `\Archive`)
	h.imap.Deliver(invitationMail("Invitation: Archived"), "Archive")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	must(t, s.FetchNewInvitations(ctx(), h.folder(model.FolderInbox).ID))
	must(t, s.FetchNewInvitations(ctx(), h.folder(model.FolderArchive).ID))

	for _, r := range append(h.rows(model.FolderInbox), h.rows(model.FolderArchive)...) {
		want := r.Subject == "Invitation: Planning"
		if r.HasBody != want {
			t.Errorf("%q has its body: %v", r.Subject, r.HasBody)
		}
	}
}

// ContactSyncTests.newMailFromContactIsFocused: bulk mail from one of the owner's contacts lands
// in Focused, as mail from a correspondent does.
func TestNewMailFromAContactIsFocused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.account.CardDAV = "http://127.0.0.1:1/"
	must(t, h.store.SaveAccount(ctx(), h.account))
	must(t, h.store.ReplaceAddressBooks(ctx(), h.account.ID, []store.BookListing{{Href: "/books/work/", Name: "Work"}}))
	books, err := h.store.AddressBooks(ctx(), h.account.ID)
	must(t, err)
	_, err = h.store.CreateContact(ctx(), model.ContactDetails{GivenName: "Bo", FamilyName: "Berg",
		Emails: []model.Labeled{{Label: "work", Value: "bo@example.org"}}}, nil, books[0].ID)
	must(t, err)
	h.imap.Deliver(msg{subject: "Club news", from: "bo@example.org", list: true}.bytes(), "INBOX")
	h.synced()
	for _, r := range h.rows(model.FolderInbox) {
		if r.InboxClass != model.InboxFocused {
			t.Errorf("%q is %s", r.Subject, r.InboxClass)
		}
	}
}

// A meeting message on a Graph account is an invitation from Graph's own type, for Graph gives no
// structure to see a calendar part in: it gets its body unopened, so the intake reads it, as an
// IMAP Inbox's invitation does. Other mail does not.
func TestAGraphMeetingMessageIsAnInvitationBeforeItIsRead(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	for _, m := range []struct{ subject, kind string }{
		{"Invitation: Planning", "#microsoft.graph.eventMessageRequest"},
		{"Cancelled: Review", "#microsoft.graph.eventMessage"},
		{"Plain", ""},
	} {
		msg := g.message(m.subject, fixedNow.Add(-time.Hour))
		msg.Type, msg.MIME = m.kind, invitationMail(m.subject)
		g.graph.PutMail(g.folders["inbox"], msg)
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	must(t, s.FetchNewInvitations(ctx(), g.folder(model.FolderInbox).ID))
	for _, r := range g.rows(model.FolderInbox) {
		want := r.Subject != "Plain"
		if r.IsInvitation != want || r.HasBody != want {
			t.Errorf("%q: invitation %v, has its body %v", r.Subject, r.IsInvitation, r.HasBody)
		}
	}
}

// ending is a syncer whose folder sync ends in err once the folder is synced.
type ending struct {
	mailSyncer
	err error
}

func (e ending) SyncFolder(ctx context.Context, f model.FolderID) error {
	if err := e.mailSyncer.SyncFolder(ctx, f); err != nil {
		return err
	}
	return e.err
}

// A folder synced with a refusal of a queued change still gets its new invitations' bodies; one
// that ended in any other failure (a sign-in, a throttle, a store fault) makes no more requests.
func TestInvitationBodiesAreFetchedAfterARefusalAndAfterNoOtherFailure(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"a refusal", refused(&SyncError{Kind: KindGraph, Err: errors.New("refused")}), true},
		{"a lost sign-in", &SyncError{Kind: KindNeedsSignIn, Err: errors.New("auth")}, false},
		{"a throttle", &SyncError{Kind: KindGraph, Err: errors.New("429")}, false},
		{"a store fault", &SyncError{Kind: KindStore, Err: errors.New("store")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGraphMail(t)
			msg := g.message("Invitation: Planning", fixedNow.Add(-time.Hour))
			msg.Type, msg.MIME = "#microsoft.graph.eventMessageRequest", invitationMail("Invitation: Planning")
			g.graph.PutMail(g.folders["inbox"], msg)
			s := g.syncer()
			must(t, s.SyncFolders(ctx()))
			if err := g.c.syncFolder(ctx(), g.account.ID, ending{s, c.err}, g.folder(model.FolderInbox)); err == nil {
				t.Fatal("the failure was lost")
			}
			rows := g.rows(model.FolderInbox)
			if len(rows) != 1 {
				t.Fatalf("%d rows", len(rows))
			}
			if rows[0].HasBody != c.want {
				t.Errorf("has its body: %v", rows[0].HasBody)
			}
		})
	}
}

// An invitation message the sync left without its body (flagged, not taken), or a Graph message
// held from before the flag existed, is fetched and handed to the intake when it is looked up.
func TestALookedUpGraphInvitationIsFetchedAndTaken(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	comp := &companion{}
	g.c, _ = g.harness.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) {
		cfg.GraphBase = func(model.Account) string { return g.graph.URL }
	})
	must(t, g.c.AccountsChanged(ctx()))
	flagged := g.message("Invitation: Flagged", fixedNow.Add(-time.Hour))
	flagged.Type, flagged.MIME = "#microsoft.graph.eventMessageRequest", invitationMail("Invitation: Flagged")
	old := g.message("Invitation: Old", fixedNow.Add(-2*time.Hour))
	old.MIME = invitationMail("Invitation: Old") // synced before the type marked it: no flag
	g.graph.PutMail(g.folders["inbox"], flagged)
	g.graph.PutMail(g.folders["inbox"], old)
	g.sync(g.syncer(), model.FolderInbox) // no coordinator pass: nothing fetched unopened
	rows := map[string]model.MessageRow{}
	for _, r := range g.rows(model.FolderInbox) {
		rows[r.Subject] = r
		if r.HasBody {
			t.Fatalf("%q has its body already", r.Subject)
		}
	}
	for _, subject := range []string{"Invitation: Flagged", "Invitation: Old"} {
		must(t, g.c.TakeInvitation(ctx(), rows[subject].ID))
		got, err := g.store.Message(ctx(), rows[subject].ID)
		must(t, err)
		if !got.HasBody || !got.IsInvitation {
			t.Errorf("%q: body %v, invitation %v", subject, got.HasBody, got.IsInvitation)
		}
		if !slices.Contains(comp.fetchedIDs(), rows[subject].ID) {
			t.Errorf("%q did not go to the intake", subject)
		}
	}
}

// A message that is no invitation is not made one by being looked up.
func TestALookedUpPlainGraphMessageStaysNoInvitation(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	comp := &companion{}
	g.c, _ = g.harness.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) {
		cfg.GraphBase = func(model.Account) string { return g.graph.URL }
	})
	must(t, g.c.AccountsChanged(ctx()))
	plain := g.message("Plain", fixedNow.Add(-time.Hour))
	plain.MIME = mail("Plain")
	g.graph.PutMail(g.folders["inbox"], plain)
	g.sync(g.syncer(), model.FolderInbox)
	row := g.rows(model.FolderInbox)[0]
	must(t, g.c.TakeInvitation(ctx(), row.ID))
	if got, err := g.store.Message(ctx(), row.ID); err != nil || got.IsInvitation {
		t.Errorf("held as an invitation: %v, %v", got.IsInvitation, err)
	}
}

// bodiesAfterRefusedChange: a queued change the server refuses, then the Inbox synced through the
// coordinator, ends with the sync's refusal and the Inbox's invitations holding their bodies.
func TestInvitationBodiesAreFetchedAfterTheServerRefusesAQueuedChange(t *testing.T) {
	t.Parallel()
	t.Run("IMAP", func(t *testing.T) {
		h := newHarness(t)
		h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
		h.imap.Deliver(mail("Plain"), "INBOX")
		s := h.synced()
		var plain model.MessageID
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "Plain" {
				plain = r.ID
			}
		}
		h.imap.RefuseStores()
		h.enqueue(model.SetRead(plain, true))
		c, _ := h.coordinator()
		if err := c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox)); err == nil {
			t.Fatal("the refusal was lost")
		}
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "Invitation: Planning" && !r.HasBody {
				t.Error("the invitation has no body")
			}
		}
	})
	t.Run("Graph", func(t *testing.T) {
		g := newGraphMail(t)
		msg := g.message("Invitation: Planning", fixedNow.Add(-time.Hour))
		msg.Type, msg.MIME = "#microsoft.graph.eventMessageRequest", invitationMail("Invitation: Planning")
		g.graph.PutMail(g.folders["inbox"], msg)
		g.graph.PutMail(g.folders["inbox"], g.message("Plain", fixedNow.Add(-2*time.Hour)))
		s := g.syncer()
		g.sync(s, model.FolderInbox)
		for _, r := range g.rows(model.FolderInbox) {
			if r.Subject == "Plain" {
				g.enqueue(model.SetRead(r.ID, true))
			}
		}
		g.graph.FailNextWith(graphserver.Failure{Status: 400, Code: "ErrorInvalidRequest"})
		err := g.c.syncFolder(ctx(), g.account.ID, s, g.folder(model.FolderInbox))
		var refusal *queueRefusal
		if !errors.As(err, &refusal) {
			t.Fatalf("err = %v", err)
		}
		for _, r := range g.rows(model.FolderInbox) {
			if r.Subject == "Invitation: Planning" && !r.HasBody {
				t.Error("the invitation has no body")
			}
		}
	})
}

// A throttle answered to a queued change is no refusal of it: it is tried again, and the server is
// asked for nothing more.
func TestAThrottleAnsweredToAQueuedChangeFetchesNoInvitationBodies(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	msg := g.message("Invitation: Planning", fixedNow.Add(-time.Hour))
	msg.Type, msg.MIME = "#microsoft.graph.eventMessageRequest", invitationMail("Invitation: Planning")
	g.graph.PutMail(g.folders["inbox"], msg)
	g.graph.PutMail(g.folders["inbox"], g.message("Plain", fixedNow.Add(-2*time.Hour)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	for _, r := range g.rows(model.FolderInbox) {
		if r.Subject == "Plain" {
			g.enqueue(model.SetRead(r.ID, true))
		}
	}
	for range lasting(429) {
		g.graph.FailNextWith(graphserver.Failure{Status: 429})
	}
	err := g.c.syncFolder(ctx(), g.account.ID, s, g.folder(model.FolderInbox))
	var refusal *queueRefusal
	if err == nil || errors.As(err, &refusal) {
		t.Fatalf("err = %v", err)
	}
	for _, r := range g.rows(model.FolderInbox) {
		if r.HasBody {
			t.Errorf("%q has its body", r.Subject)
		}
	}
}

// The fetch of new invitations' bodies stops at a server asking to come back later, as at a lost
// connection, and goes on past any other failure.
func TestFetchingInvitationBodiesStopsWhenTheServerAsksToWait(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		err   error
		stops bool
	}{
		{"a Graph throttle", &SyncError{Kind: KindGraph, Err: graph.ErrThrottled}, true},
		{"an IMAP unavailable", &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}, true},
		{"an IMAP limit", &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "LIMIT"}}, true},
		{"an IMAP mailbox in use", &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "INUSE"}}, true},
		{"an IMAP over quota", &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "OVERQUOTA"}}, false},
		{"an IMAP server bug", &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "SERVERBUG"}}, false},
		{"a Graph 500", &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindStatus, Status: 500}}, false},
		{"another failure", &SyncError{Kind: KindIMAP, Err: imap.ErrNo}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(invitationMail("Invitation: One"), "INBOX")
			h.imap.Deliver(invitationMail("Invitation: Two"), "INBOX")
			h.synced()
			calls := 0
			err := fetchNewInvitations(ctx(), h.store, h.account.ID, h.folder(model.FolderInbox).ID,
				func(context.Context, model.MessageID) error { calls++; return c.err })
			if wantCalls := map[bool]int{true: 1, false: 2}[c.stops]; calls != wantCalls || (err != nil) != c.stops {
				t.Errorf("%d calls (want %d), err %v", calls, wantCalls, err)
			}
		})
	}
}

// A queued change that keeps failing with a server's own failure (a Graph 500, an IMAP NO
// [SERVERBUG]) is an ordinary failure, tried again at every sync: the Inbox's invitations are
// fetched all the same, so they are not held back for good.
func TestInvitationBodiesAreFetchedWhileAQueuedChangeKeepsGettingAServerFailure(t *testing.T) {
	t.Parallel()
	t.Run("IMAP", func(t *testing.T) {
		h := newHarness(t)
		h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
		h.imap.Deliver(mail("Plain"), "INBOX")
		s := h.synced()
		var plain model.MessageID
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "Plain" {
				plain = r.ID
			}
		}
		box := h.makeFolder("Box", nil)
		h.enqueue(model.MoveTo(plain, box.ID))
		h.imap.Refuse("CREATE", "Box", "NO [SERVERBUG]", 0)
		c, _ := h.coordinator()
		if err := c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox)); err == nil {
			t.Fatal("the failure was lost")
		}
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "Invitation: Planning" && !r.HasBody {
				t.Error("the invitation has no body")
			}
		}
	})
	t.Run("Graph", func(t *testing.T) {
		g := newGraphMail(t)
		msg := g.message("Invitation: Planning", fixedNow.Add(-time.Hour))
		msg.Type, msg.MIME = "#microsoft.graph.eventMessageRequest", invitationMail("Invitation: Planning")
		g.graph.PutMail(g.folders["inbox"], msg)
		g.graph.PutMail(g.folders["inbox"], g.message("Plain", fixedNow.Add(-2*time.Hour)))
		s := g.syncer()
		g.sync(s, model.FolderInbox)
		for _, r := range g.rows(model.FolderInbox) {
			if r.Subject == "Plain" {
				g.enqueue(model.SetRead(r.ID, true))
			}
		}
		g.graph.FailNextWith(graphserver.Failure{Status: 500})
		if err := g.c.syncFolder(ctx(), g.account.ID, s, g.folder(model.FolderInbox)); err == nil {
			t.Fatal("the failure was lost")
		}
		for _, r := range g.rows(model.FolderInbox) {
			if r.Subject == "Invitation: Planning" && !r.HasBody {
				t.Error("the invitation has no body")
			}
		}
	})
}

// The IMAP twin of the Graph throttle: a queued change the server answers NO [UNAVAILABLE] is no
// refusal of it, and the server is asked for no invitation bodies.
func TestAnUnavailableAnsweredToAQueuedChangeFetchesNoInvitationBodies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
	h.imap.Deliver(mail("Plain"), "INBOX")
	s := h.synced()
	var plain model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "Plain" {
			plain = r.ID
		}
	}
	box := h.makeFolder("Box", nil)
	h.enqueue(model.MoveTo(plain, box.ID))
	h.imap.Refuse("CREATE", "Box", "NO [UNAVAILABLE]", 0)
	c, _ := h.coordinator()
	err := c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox))
	var refusal *queueRefusal
	if err == nil || errors.As(err, &refusal) {
		t.Fatalf("err = %v", err)
	}
	for _, r := range h.rows(model.FolderInbox) {
		if r.HasBody {
			t.Errorf("%q has its body", r.Subject)
		}
	}
}
