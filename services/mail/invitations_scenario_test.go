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

// TestInvitationsGetTheirBodies is how an invitation is told from other mail before it is opened,
// and how its body comes to be held for the calendar's intake: by the calendar part a message's
// structure names (IMAP) or Graph's own message type, in the Inbox's new mail only, after a sync
// that ended well or in a refusal of a queued change and after no other failure, and when it is
// looked up.
func TestInvitationsGetTheirBodies(t *testing.T) {
	t.Parallel()
	if !t.Run("a calendar part that invites or names no method makes an invitation, a published one or none does not", func(t *testing.T) {
		for _, method := range []string{"REQUEST", " cancel ", ""} {
			if !mayBeInvitation([]calendarPart{{Method: method}}) {
				t.Errorf("%q is no invitation", method)
			}
		}
		if mayBeInvitation([]calendarPart{{Method: "PUBLISH"}}) || mayBeInvitation(nil) {
			t.Error("a published calendar or no part is an invitation")
		}
	}) {
		return
	}

	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	bodyOf := func(subject string) bool {
		t.Helper()
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == subject {
				return r.HasBody
			}
		}
		t.Fatalf("no %q", subject)
		return false
	}
	// plainAndInvitation delivers a plain message and an invitation, synced as the Inbox is.
	plainAndInvitation := func(tag string) model.MessageID {
		t.Helper()
		h.imap.Deliver(invitationMail("Invitation: "+tag), "INBOX")
		h.imap.Deliver(mail("Plain "+tag), "INBOX")
		must(t, s.SyncFolder(ctx(), inbox))
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "Plain "+tag {
				return r.ID
			}
		}
		t.Fatal("not synced")
		return 0
	}

	if !t.Run("the Inbox's new invitations get their body and other mail, in the Inbox or elsewhere, does not", func(t *testing.T) {
		h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
		h.imap.Deliver(mail("Plain"), "INBOX")
		h.imap.Deliver(invitationMail("Invitation: Archived"), "Archive")
		must(t, s.SyncFolder(ctx(), inbox))
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
		must(t, s.FetchNewInvitations(ctx(), inbox))
		must(t, s.FetchNewInvitations(ctx(), h.folder(model.FolderArchive).ID))
		for _, r := range append(h.rows(model.FolderInbox), h.rows(model.FolderArchive)...) {
			if want := r.Subject == "Invitation: Planning"; r.HasBody != want {
				t.Errorf("%q has its body: %v", r.Subject, r.HasBody)
			}
		}
	}) {
		return
	}

	if !t.Run("a sync of the Inbox through the coordinator takes the invitations even while a queued change keeps getting a server failure, and stops where the server asks to wait", func(t *testing.T) {
		c, _ := h.coordinator()
		// A server's own failure (NO [SERVERBUG]) waits for the change's next try, the sync goes through.
		plain := plainAndInvitation("Bug")
		box := h.makeFolder("BoxA", nil)
		h.enqueue(model.MoveTo(plain, box.ID))
		h.imap.Refuse("CREATE", "BoxA", "NO [SERVERBUG]", 1)
		h.imap.Deliver(invitationMail("Invitation: Bug two"), "INBOX")
		must(t, c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox)))
		if !bodyOf("Invitation: Bug two") {
			t.Error("the invitation has no body after a server failure")
		}
		must(t, s.RunActions(ctx()))
		// NO [UNAVAILABLE] is no refusal and asks to wait: the server is asked for no more.
		plain = plainAndInvitation("Wait")
		box = h.makeFolder("BoxB", nil)
		h.enqueue(model.MoveTo(plain, box.ID))
		h.imap.Refuse("CREATE", "BoxB", "NO [UNAVAILABLE]", lastingNo)
		h.imap.Deliver(invitationMail("Invitation: Wait two"), "INBOX")
		err := c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox))
		var refusal *queueRefusal
		if err == nil || errors.As(err, &refusal) {
			t.Fatalf("err = %v", err)
		}
		if bodyOf("Invitation: Wait two") {
			t.Error("the invitation has its body though the server asked to wait")
		}
		must(t, s.RunActions(ctx()))
		// A change the server refuses for good: the refusal is the change's, the sync goes through.
		plain = plainAndInvitation("Refused")
		h.imap.RefuseStores()
		h.enqueue(model.SetRead(plain, true))
		h.imap.Deliver(invitationMail("Invitation: Refused two"), "INBOX")
		must(t, c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox)))
		if !bodyOf("Invitation: Refused two") {
			t.Error("the invitation has no body after a refusal")
		}
	}) {
		return
	}

	if !t.Run("fetching the new invitations stops where the server asks to come back later and goes on past any other failure", func(t *testing.T) {
		o := newHarness(t)
		o.imap.Deliver(invitationMail("Invitation: One"), "INBOX")
		o.imap.Deliver(invitationMail("Invitation: Two"), "INBOX")
		o.synced()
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
			calls := 0
			err := fetchNewInvitations(ctx(), o.store, o.account.ID, o.folder(model.FolderInbox).ID,
				func(context.Context, model.MessageID) error { calls++; return c.err })
			if wantCalls := map[bool]int{true: 1, false: 2}[c.stops]; calls != wantCalls || (err != nil) != c.stops {
				t.Errorf("%s: %d calls (want %d), err %v", c.name, calls, wantCalls, err)
			}
		}
	}) {
		return
	}

	if !t.Run("over Graph a meeting message is an invitation by Graph's own type, before it is read, through the failures a sync may end in, and when it is looked up", func(t *testing.T) {
		g := newGraphMail(t)
		comp := &companion{}
		g.c, _ = g.harness.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) {
			cfg.GraphBase = func(model.Account) string { return g.graph.URL }
		})
		must(t, g.c.AccountsChanged(ctx()))
		putMeeting := func(subject, kind string, age time.Duration) {
			m := g.message(subject, fixedNow.Add(-age))
			m.Type, m.MIME = kind, invitationMail(subject)
			g.graph.PutMail(g.folders["inbox"], m)
		}
		putPlain := func(subject string) {
			m := g.message(subject, fixedNow.Add(-2*time.Hour))
			m.MIME = mail(subject)
			g.graph.PutMail(g.folders["inbox"], m)
		}
		rowOf := func(subject string) model.MessageRow {
			t.Helper()
			for _, r := range g.rows(model.FolderInbox) {
				if r.Subject == subject {
					return r
				}
			}
			t.Fatalf("no %q", subject)
			return model.MessageRow{}
		}
		s := g.syncer()
		putMeeting("Invitation: Planning", "#microsoft.graph.eventMessageRequest", time.Hour)
		putMeeting("Cancelled: Review", "#microsoft.graph.eventMessage", 2*time.Hour)
		putPlain("Plain")
		g.sync(s, model.FolderInbox)
		inboxID := g.folder(model.FolderInbox).ID
		// Synced but not fetched yet by the coordinator: the sync alone holds no body, the intake's fetch does.
		for _, r := range g.rows(model.FolderInbox) {
			if r.HasBody {
				t.Fatalf("%q has its body already", r.Subject)
			}
		}
		must(t, s.FetchNewInvitations(ctx(), inboxID))
		for _, r := range g.rows(model.FolderInbox) {
			want := r.Subject != "Plain"
			if r.IsInvitation != want || r.HasBody != want {
				t.Errorf("%q: invitation %v, has its body %v", r.Subject, r.IsInvitation, r.HasBody)
			}
		}
		// A message synced from before the type marked it, and one flagged but not taken, are
		// fetched and handed to the intake when looked up; a plain one stays no invitation.
		old := g.message("Invitation: Old", fixedNow.Add(-3*time.Hour))
		old.MIME = invitationMail("Invitation: Old")
		g.graph.PutMail(g.folders["inbox"], old)
		putMeeting("Invitation: Flagged", "#microsoft.graph.eventMessageRequest", 4*time.Hour)
		putPlain("Plain two")
		g.sync(s, model.FolderInbox)
		for _, subject := range []string{"Invitation: Flagged", "Invitation: Old"} {
			must(t, g.c.TakeInvitation(ctx(), rowOf(subject).ID))
			got, err := g.store.Message(ctx(), rowOf(subject).ID)
			must(t, err)
			if !got.HasBody || !got.IsInvitation || !slices.Contains(comp.fetchedIDs(), rowOf(subject).ID) {
				t.Errorf("%q: body %v, invitation %v, taken by the intake %v", subject, got.HasBody, got.IsInvitation,
					slices.Contains(comp.fetchedIDs(), rowOf(subject).ID))
			}
		}
		must(t, g.c.TakeInvitation(ctx(), rowOf("Plain two").ID))
		if got, err := g.store.Message(ctx(), rowOf("Plain two").ID); err != nil || got.IsInvitation {
			t.Errorf("held as an invitation: %v, %v", got.IsInvitation, err)
		}
		// A folder synced with a refusal of a queued change still gets its invitations' bodies; one
		// that ended in any other failure makes no more requests.
		for i, c := range []struct {
			name string
			err  error
			want bool
		}{
			{"a refusal", refused(&SyncError{Kind: KindGraph, Err: errors.New("refused")}), true},
			{"a lost sign-in", &SyncError{Kind: KindNeedsSignIn, Err: errors.New("auth")}, false},
			{"a throttle", &SyncError{Kind: KindGraph, Err: errors.New("429")}, false},
			{"a store fault", &SyncError{Kind: KindStore, Err: errors.New("store")}, false},
		} {
			subject := "Invitation: Ended " + c.name
			putMeeting(subject, "#microsoft.graph.eventMessageRequest", time.Duration(10+i)*time.Hour)
			if err := g.c.syncFolder(ctx(), g.account.ID, ending{s, c.err}, g.folder(model.FolderInbox)); err == nil {
				t.Fatalf("%s: the failure was lost", c.name)
			}
			if got := rowOf(subject).HasBody; got != c.want {
				t.Errorf("%s: has its body %v", c.name, got)
			}
		}
		// A queued change Graph refuses (400) is the change's: the sync goes through and takes the
		// invitations; a throttle is no refusal and asks for nothing more; a 500 waits for its
		// next try and the sync goes through.
		for _, c := range []struct {
			name    string
			failure graphserver.Failure
			times   int
			want    bool
		}{
			{"a refusal", graphserver.Failure{Status: 400, Code: "ErrorInvalidRequest"}, 1, true},
			{"a throttle", graphserver.Failure{Status: 429}, lasting(429), false},
			{"a server failure", graphserver.Failure{Status: 500}, 1, true},
		} {
			putPlain("Plain " + c.name)
			g.sync(s, model.FolderInbox)
			g.enqueue(model.SetRead(rowOf("Plain "+c.name).ID, true))
			subject := "Invitation: Queued " + c.name
			putMeeting(subject, "#microsoft.graph.eventMessageRequest", 20*time.Hour)
			for range c.times {
				g.graph.FailNextWith(c.failure)
			}
			err := g.c.syncFolder(ctx(), g.account.ID, s, g.folder(model.FolderInbox))
			var refusal *queueRefusal
			if c.want && err != nil && !errors.As(err, &refusal) {
				t.Fatalf("%s: err = %v", c.name, err)
			}
			if !c.want && (err == nil || errors.As(err, &refusal)) {
				t.Fatalf("%s: err = %v", c.name, err)
			}
			if got := slices.ContainsFunc(g.rows(model.FolderInbox), func(r model.MessageRow) bool { return r.Subject == subject && r.HasBody }); got != c.want {
				t.Errorf("%s: the invitation has its body: %v", c.name, got)
			}
			must(t, s.RunActions(ctx()))
		}
	}) {
		return
	}

	t.Run("new mail from one of the owner's contacts lands in Focused, bulk or not", func(t *testing.T) {
		c := newHarness(t)
		c.account.CardDAV = "http://127.0.0.1:1/"
		must(t, c.store.SaveAccount(ctx(), c.account))
		must(t, c.store.ReplaceAddressBooks(ctx(), c.account.ID, []store.BookListing{{Href: "/books/work/", Name: "Work"}}))
		books, err := c.store.AddressBooks(ctx(), c.account.ID)
		must(t, err)
		_, err = c.store.CreateContact(ctx(), model.ContactDetails{GivenName: "Bo", FamilyName: "Berg",
			Emails: []model.Labeled{{Label: "work", Value: "bo@example.org"}}}, nil, books[0].ID)
		must(t, err)
		c.imap.Deliver(msg{subject: "Club news", from: "bo@example.org", list: true}.bytes(), "INBOX")
		c.synced()
		for _, r := range c.rows(model.FolderInbox) {
			if r.InboxClass != model.InboxFocused {
				t.Errorf("%q is %s", r.Subject, r.InboxClass)
			}
		}
	})
}
