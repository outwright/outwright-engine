// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// iMIPMail is an invitation by mail from the organiser (RFC 6047) carrying ics.
func iMIPMail(ics, method string) []byte {
	lines := []string{"From: Org <" + organizer + ">", "To: " + imapserver.User, "Subject: Invitation: Planning",
		"Date: Thu, 19 Nov 2026 07:00:00 +0000", "Message-ID: <" + method + "@example.org>", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=" + method, "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

// mailed is an invitation's calendar object as the organiser mails it, its method given.
func mailed(method, status string, sequence int) string {
	start := now.Add(24 * time.Hour)
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + method, "BEGIN:VEVENT",
		"UID:inv@example.org", "DTSTAMP:20261119T070000Z", "SEQUENCE:" + string(rune('0'+sequence)), "STATUS:" + status,
		"DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Planning",
		"ORGANIZER;CN=Org:mailto:" + organizer, "ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:" + organizer,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + imapserver.User, "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// inboxMessage is the id of the Inbox's message at uid.
func (f *fixture) inboxMessage(uid uint32) string {
	f.t.Helper()
	inbox := f.env.Folder(f.t, f.account.ID, model.FolderInbox)
	id, ok := f.env.Messages(f.t, inbox.ID)[uid]
	if !ok {
		f.t.Fatalf("no message at %d", uid)
	}
	return id.Wire()
}

// An invitation by mail is read for its card: what it is, the meeting as the calendar holds it,
// and what the owner can do; answering it changes what the card says.
func TestAnInvitationInAMessageIsReadForItsCard(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	uid := f.imap.Deliver(iMIPMail(mailed("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
	f.connect()
	f.env.Sync(t)
	message := f.inboxMessage(uid)

	a, _ := answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": message}, "")
	inv := a.Invitation
	if inv.Method != "request" || !inv.Shown || !inv.CanAnswer || inv.CanRemove || inv.Outdated || inv.Event == nil {
		t.Fatalf("invitation %+v", inv)
	}
	if inv.Event.Title != "Planning" || inv.Event.Organizer == nil || inv.Event.Organizer.Email != organizer || !inv.CanWithholdReply {
		t.Errorf("event %+v, withhold %v", inv.Event, inv.CanWithholdReply)
	}
	if _, err := f.run("calendar.respond", map[string]string{"id": inv.Event.ID, "answer": "accept", "send": "no"}); err != nil {
		t.Fatal(err)
	}
	a, _ = answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": message}, "")
	if a.Invitation.Event == nil || a.Invitation.Event.Response != "accepted" {
		t.Errorf("after the answer %+v", a.Invitation.Event)
	}
}

// An invitation the calendar does not hold yet says it waits for the calendar, so its reader
// learns why there is nothing to answer yet rather than seeing a bare title.
func TestAnInvitationNotInTheCalendarYetSaysItWaits(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.RemoveCalendar(f.work)
	uid := f.imap.Deliver(iMIPMail(mailed("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
	f.connect()
	f.env.Sync(t)
	a, _ := answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": f.inboxMessage(uid)}, "")
	if inv := a.Invitation; !inv.WaitsForCalendar || inv.Event != nil || inv.CanAnswer || inv.Title != "Planning" {
		t.Errorf("invitation %+v", inv)
	}
}

// A cancellation that came before there was a calendar waits for nothing: there is nothing to
// answer, and it says it is a cancellation.
func TestACancellationNotInTheCalendarDoesNotWait(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.RemoveCalendar(f.work)
	uid := f.imap.Deliver(iMIPMail(mailed("CANCEL", "CANCELLED", 1), "CANCEL"), "INBOX")
	f.connect()
	f.env.Sync(t)
	a, said := answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": f.inboxMessage(uid)}, "")
	if inv := a.Invitation; inv.Method != "cancel" || inv.WaitsForCalendar {
		t.Errorf("cancellation %+v (%s)", inv, said.Answer)
	}
}

// The organiser's cancellation offers Remove from calendar, which takes the meeting out.
func TestACancellationIsRemovedFromTheCalendar(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.imap.Deliver(iMIPMail(mailed("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
	f.connect()
	f.env.Sync(t)
	cancel := f.imap.Deliver(iMIPMail(mailed("CANCEL", "CANCELLED", 1), "CANCEL"), "INBOX")
	f.env.Sync(t)

	a, _ := answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": f.inboxMessage(cancel)}, "")
	inv := a.Invitation
	if inv.Method != "cancel" || !inv.Shown || !inv.CanRemove || inv.CanAnswer || inv.Event == nil {
		t.Fatalf("cancellation %+v", inv)
	}
	if _, err := f.run("calendar.remove_cancelled", map[string]string{"id": inv.Event.ID}); err != nil {
		t.Fatal(err)
	}
	if got := titles(f.events(nil)); len(got) != 0 {
		t.Errorf("still in the calendar: %v", got)
	}
	if _, err := f.run("calendar.remove_cancelled", map[string]string{"id": inv.Event.ID}); code(err) != protocol.CodeNotFound {
		t.Errorf("removed twice: %v", err)
	}
}

// A lookup of a message the calendar holds no record for asks for it to be taken, then reads
// again and answers from the record the intake made; one it holds a record for is answered as is.
func TestALookupAsksForAnInvitationWithoutARecordToBeTaken(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	uid := f.imap.Deliver(iMIPMail(mailed("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
	// Nothing is synced yet: the first message the store will hold is the invitation, and the
	// lookup's ask is what brings it in and takes it.
	first := model.MessageID(1)
	f.kicks.onTake = func() { f.env.Sync(t) }
	a, _ := answer[calendarcmd.InvitationAnswer](f, "calendar.invitation", map[string]string{"message": first.Wire()}, "")
	if got := f.inboxMessage(uid); got != first.Wire() {
		t.Fatalf("the invitation is %s", got)
	}
	if len(f.kicks.taken) != 1 || f.kicks.taken[0] != first {
		t.Fatalf("asked for %v to be taken", f.kicks.taken)
	}
	if inv := a.Invitation; inv.Method != "request" || inv.Title != "Planning" {
		t.Errorf("answered %+v", inv)
	}
	f.kicks.onTake = nil
	if _, err := f.run("calendar.invitation", map[string]string{"message": first.Wire()}); err != nil {
		t.Fatal(err)
	}
	if len(f.kicks.taken) != 1 {
		t.Errorf("a message with a record was asked for again: %v", f.kicks.taken)
	}
}

// A message read as no invitation has none; a retry of a reply that never failed does nothing.
func TestAPlainMessageHasNoInvitation(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	uid := f.imap.Deliver([]byte("From: bo@example.org\r\nTo: "+imapserver.User+"\r\nSubject: Hej\r\nDate: Thu, 19 Nov 2026 07:00:00 +0000\r\n\r\nHej\r\n"), "INBOX")
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.connect()
	f.env.Sync(t)
	if _, err := f.run("calendar.invitation", map[string]string{"message": f.inboxMessage(uid)}); code(err) != protocol.CodeNotFound {
		t.Errorf("a plain message: %v", err)
	}
	if _, err := f.run("calendar.retry_reply", map[string]string{"id": f.only("Planning").ID}); err != nil {
		t.Errorf("a retry with nothing failed: %v", err)
	}
}

// replyMail is a guest's answer by mail to the account's own meeting.
func replyMail(from string) []byte {
	start := now.Add(24 * time.Hour)
	ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REPLY", "BEGIN:VEVENT",
		"UID:own@example.org", "DTSTAMP:20261119T070000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)),
		"SUMMARY:Review", "ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + from,
		"END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
	lines := []string{"From: " + from, "To: " + imapserver.User, "Subject: Accepted: Review",
		"Date: Thu, 19 Nov 2026 07:00:00 +0000", "Message-ID: <reply-" + from + ">", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "Accepted.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REPLY", "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

// A reply is shown only from a guest of a meeting the account organises; anyone else's is an
// ordinary message.
func TestAReplyIsShownOnlyFromAGuest(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(event("own@example.org", "Review", 24, "ORGANIZER:mailto:"+imapserver.User,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bo@example.org"), "own", f.work)
	guest := f.imap.Deliver(replyMail("bo@example.org"), "INBOX")
	stranger := f.imap.Deliver(replyMail("eve@example.org"), "INBOX")
	f.connect()
	f.env.Sync(t)
	for uid, shown := range map[uint32]bool{guest: true, stranger: false} {
		res, err := f.run("calendar.invitation", map[string]string{"message": f.inboxMessage(uid)})
		if err != nil {
			t.Fatalf("%d: %v", uid, err)
		}
		inv := payload[calendarcmd.InvitationAnswer](t, res).Invitation
		if inv.Method != "reply" || inv.Shown != shown || inv.CanAnswer {
			t.Errorf("reply from %d: %+v", uid, inv)
		}
	}
}

// Removing a cancelled meeting and sending a failed reply again touch the account the event is
// in, so the gate applies that account's rule, never the default calendar's.
func TestRemoveCancelledAndRetryReplyGateTheEventsAccount(t *testing.T) {
	f := newFixture(t)
	f.connect()
	other := davserver.StartCalDAV(t, davserver.Options{})
	home := other.AddCalendar("Home", davserver.Calendar{})
	other.PutEvent(event("p", "Planning", 2), "p", home)
	second := f.env.AddAccount(t, "Other", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) { a.CalDAV, a.CardDAVOff = other.URL("/").String(), true })
	defaults := f.accountsOf("calendar.create", map[string]string{"title": "x", "start": "2026-11-20"})
	if slices.Equal(defaults, []model.AccountID{second.ID}) {
		t.Fatalf("the default calendar is in the event's account; the test proves nothing")
	}
	id := f.only("Planning").ID
	for _, name := range []string{"calendar.remove_cancelled", "calendar.retry_reply"} {
		if got := f.accountsOf(name, map[string]string{"id": id}); !slices.Equal(got, []model.AccountID{second.ID}) {
			t.Errorf("%s gates %v, want the event's account %v", name, got, second.ID)
		}
	}
}

// accountsOf is the accounts the gate applies its rules of for a command with params.
func (f *fixture) accountsOf(name string, params map[string]string) []model.AccountID {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		f.t.Fatal(err)
	}
	accounts, err := spec.Accounts(ctx, commands.Request{Params: resolved})
	if err != nil {
		f.t.Fatal(err)
	}
	return accounts
}
