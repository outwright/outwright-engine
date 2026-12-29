// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// unfolded is a calendar object with its folded lines joined (RFC 5545 section 3.1).
func unfolded(ics string) string { return strings.ReplaceAll(ics, "\r\n ", "") }

// mailed is each mail the fake SMTP server got: to whom, and its calendar part's METHOD.
func (f *fixture) mailed() map[string][]string {
	f.t.Helper()
	out := map[string][]string{}
	for _, m := range f.smtp.Received() {
		method := ""
		for _, line := range strings.Split(unfolded(calendarPart(f.t, string(m.Data))), "\r\n") {
			if v, ok := strings.CutPrefix(line, "METHOD:"); ok {
				method = v
			}
		}
		for _, to := range m.To {
			out[to] = append(out[to], method)
		}
	}
	return out
}

// askOf is the question a command asks the owner, its report read into T.
func askOf[T any](f *fixture, name string, params map[string]string) (T, protocol.Ask) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		f.t.Fatal(err)
	}
	req := commands.Request{Params: resolved}
	if spec.Prepare != nil {
		if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
			f.t.Fatalf("%s: prepared %v", name, err)
		}
	}
	ask := spec.Confirm(req)
	var out T
	if err := json.Unmarshal(ask.Report, &out); err != nil {
		f.t.Fatalf("%s: report %s: %v", name, ask.Report, err)
	}
	return out, ask
}

type meetingReport struct {
	Title       string   `json:"title"`
	Start       string   `json:"start"`
	StartBefore string   `json:"start_before"`
	Guests      int      `json:"guests"`
	Invited     []string `json:"invited"`
	Uninvited   []string `json:"uninvited"`
	Repeats     bool     `json:"repeats"`
	Dropped     int      `json:"dropped"`
}

// iMIPMail is an invitation by mail from the organiser (RFC 6047) carrying ics.
func iMIPMail(ics, method string) []byte {
	lines := []string{"From: Org <" + organizer + ">", "To: " + imapserver.User, "Subject: Invitation: Planning",
		"Date: Thu, 19 Nov 2026 07:00:00 +0000", "Message-ID: <" + method + "@example.org>", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=" + method, "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

// mailedICS is an invitation's calendar object as the organiser mails it, its method given.
func mailedICS(method, status string, sequence int) string {
	start := now.Add(24 * time.Hour)
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + method, "BEGIN:VEVENT",
		"UID:inv@example.org", "DTSTAMP:20261119T070000Z", "SEQUENCE:" + string(rune('0'+sequence)), "STATUS:" + status,
		"DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Planning",
		"ORGANIZER;CN=Org:mailto:" + organizer, "ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:" + organizer,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + imapserver.User, "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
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

// counterMail is bo's proposal for the account's meeting m1 by mail.
func counterMail(method, from, uid string) []byte {
	start := now.Add(48 * time.Hour)
	ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + method, "BEGIN:VEVENT",
		"UID:" + uid, "SEQUENCE:0", "DTSTAMP:20261119T070000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)),
		"SUMMARY:Review", "ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=TENTATIVE:mailto:" + from, "COMMENT:Thursday?",
		"END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
	lines := []string{"From: " + from, "To: " + imapserver.User, "Subject: New time proposed: Review",
		"Date: Thu, 19 Nov 2026 07:00:00 +0000", "Message-ID: <" + method + "-" + uid + "-" + from + ">", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "A new time.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=" + method, "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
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

// card is the invitation the message at uid carries.
func (f *fixture) card(uid uint32) calendarcmd.Invitation {
	f.t.Helper()
	res, err := f.run("calendar.invitation", map[string]string{"message": f.inboxMessage(uid)})
	if err != nil {
		f.t.Fatalf("%d: %v", uid, err)
	}
	return payload[calendarcmd.InvitationAnswer](f.t, res).Invitation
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

// Meetings and invitations: making a meeting and telling its guests, changing and cancelling it,
// guests' answers and proposals, and invitations read in a message. Guests are at most three.
func TestMeetingsAndInvitations(t *testing.T) {
	var reply, stranger, invited uint32
	build := func(schedules bool) *fixture {
		f := newFixtureWith(t, calendarcmd.Limits{MaxGuests: 3})
		if !schedules {
			f.caldav.StopAutoScheduling()
		}
		f.caldav.PutEvent(event("p", "Lunch", 2), "p", f.work)
		f.caldav.PutEvent(invitation("inv", "Kickoff"), "inv", f.work)
		f.caldav.PutEvent(meeting("m", "Board", 4, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:dee@example.org"), "m", f.work)
		f.caldav.PutEvent(meeting("s", "Weekly", 5, "RRULE:FREQ=DAILY;COUNT=3"), "s", f.work)
		f.caldav.PutEvent(event("own@example.org", "Review", 24, "ORGANIZER:mailto:"+imapserver.User, "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bo@example.org"), "own", f.work)
		f.caldav.PutEvent(meeting("m1", "Offsite", 24, "SEQUENCE:0"), "m1", f.work)
		reply = f.imap.Deliver(replyMail("bo@example.org"), "INBOX")
		stranger = f.imap.Deliver(replyMail("eve@example.org"), "INBOX")
		invited = f.imap.Deliver(iMIPMail(mailedICS("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
		f.connect()
		f.env.Sync(t)
		return f
	}
	f := build(true)

	if !t.Run("a meeting made here is the account's, on a server that schedules it mails nothing, and guests are checked", func(t *testing.T) {
		start := now.Add(3 * time.Hour).Format(time.RFC3339)
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Sync", "start": start, "guests": "bo@example.org"}, "")
		if a.Event.Organizer == nil || a.Event.Organizer.Email != imapserver.User || len(a.Event.Attendees) != 1 {
			t.Fatalf("made %+v", a.Event)
		}
		f.env.SendChanges(t)
		if ics := unfolded(f.serverObject("SUMMARY:Sync")); !strings.Contains(ics, "bo@example.org") || len(f.smtp.Received()) != 0 {
			t.Errorf("on the server %q, %d mails sent", ics, len(f.smtp.Received()))
		}
		for _, guests := range []string{"", imapserver.User, "not an address", "a@example.org,b@example.org,c@example.org,d@example.org"} {
			if _, err := f.run("calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z", "guests": guests}); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%.40q: %v", guests, err)
			}
		}
		if slices.Contains(titles(f.every(nil)), "Review2") {
			t.Error("a bad meeting was made")
		}
	}) {
		return
	}
	f = build(false)
	if !t.Run("where the server does not schedule each guest is mailed the invitation, and a change tells the guests it keeps, the new one and the one taken off", func(t *testing.T) {
		start := now.Add(6 * time.Hour).Format(time.RFC3339)
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Retro", "start": start,
			"guests": "Bo <bo@example.org>; cy@example.org, " + imapserver.User}, "")
		if len(a.Event.Attendees) != 2 {
			t.Fatalf("made %+v", a.Event)
		}
		f.env.SendChanges(t)
		got := f.mailed()
		if !slices.Equal(got["bo@example.org"], []string{"REQUEST"}) || !slices.Equal(got["cy@example.org"], []string{"REQUEST"}) {
			t.Errorf("mailed %v", got)
		}
		moved := now.Add(9 * time.Hour)
		c, _ := answer[calendarcmd.EventAnswer](f, "calendar.update_meeting", map[string]string{"id": f.only("Board").ID,
			"start": moved.Format(time.RFC3339), "invite": "cy@example.org", "uninvite": "BO@example.org"}, "")
		var emails []string
		for _, g := range c.Event.Attendees {
			emails = append(emails, g.Email)
		}
		if slices.Sort(emails); !slices.Equal(emails, []string{"cy@example.org", "dee@example.org", imapserver.User}) {
			t.Errorf("attendees %q", emails)
		}
		f.env.SendChanges(t)
		got = f.mailed()
		if !slices.Equal(got["dee@example.org"], []string{"REQUEST"}) || !slices.Equal(got["cy@example.org"], []string{"REQUEST", "REQUEST"}) || !slices.Equal(got["bo@example.org"], []string{"REQUEST", "CANCEL"}) {
			t.Errorf("mailed %v", got)
		}
	}) {
		return
	}
	if !t.Run("only the owner's meeting is changed as a meeting, an event is made one by inviting, and a guest taken off must be one", func(t *testing.T) {
		if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Kickoff").ID, "title": "Mine"}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("an invitation: %v", err)
		}
		if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Lunch").ID, "title": "Long lunch"}); code(err) != calendarcmd.CodeNoGuests {
			t.Errorf("no guests: %v", err)
		}
		if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Board").ID, "uninvite": "zed@example.org"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("not a guest: %v", err)
		}
		if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": f.only("Lunch").ID}); code(err) != calendarcmd.CodeNoGuests {
			t.Errorf("cancel without guests: %v", err)
		}
		if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": f.only("Kickoff").ID}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("cancel an invitation: %v", err)
		}
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.update_meeting", map[string]string{"id": f.only("Lunch").ID, "invite": "bo@example.org"}, "")
		if a.Event.Organizer == nil || a.Event.Organizer.Email != imapserver.User {
			t.Errorf("changed %+v", a.Event)
		}
	}) {
		return
	}
	if !t.Run("the owner's questions name the meeting, the time it moves from and to, the guests told, who is invited and taken off, and say it in local time", func(t *testing.T) {
		id := f.only("Board").ID
		made, _ := askOf[meetingReport](f, "calendar.create_meeting", map[string]string{"title": "Review2", "start": "2026-11-20T10:00:00Z", "guests": "bo@example.org, cy@example.org"})
		if made.Title != "Review2" || made.Guests != 2 || !slices.Equal(made.Invited, []string{"bo@example.org", "cy@example.org"}) {
			t.Errorf("create %+v", made)
		}
		changed, ask := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": id, "start": "2026-11-20T10:00:00Z", "invite": "zed@example.org", "uninvite": "cy@example.org"})
		if changed.Title != "Board" || changed.StartBefore == "" || changed.Start != "2026-11-20T10:00:00Z" || !slices.Equal(changed.Invited, []string{"zed@example.org"}) || !slices.Equal(changed.Uninvited, []string{"cy@example.org"}) {
			t.Errorf("update %+v", changed)
		}
		local := protocol.Span(time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC), time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC), false, now, stockholm)
		if !strings.Contains(ask.Text, local) || strings.Contains(ask.Text, ":00Z") {
			t.Errorf("%q does not say %q", ask.Text, local)
		}
		renamed, _ := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": id, "title": "Board (moved)"})
		if renamed.Title != "Board (moved)" || renamed.StartBefore != "" || renamed.Start != "" {
			t.Errorf("a new title %+v", renamed)
		}
		for name, params := range map[string]map[string]string{
			"calendar.create_meeting": {"title": "Review2", "start": "2026-11-20T10:00:00Z", "guests": "bo@example.org"},
			"calendar.update_meeting": {"id": id, "title": "Board (moved)"},
			"calendar.cancel_meeting": {"id": id},
		} {
			spec, _, _ := f.registry.Resolve(name, params)
			if spec.Class != protocol.ClassSend {
				t.Errorf("%s is %s", name, spec.Class)
			}
			if got := f.accountsOf(name, params); !slices.Equal(got, []model.AccountID{f.account.ID}) {
				t.Errorf("%s: accounts %v", name, got)
			}
			if _, err := f.runAs(true, name, params, ""); code(err) != protocol.CodeRefused {
				t.Errorf("%s under the drafts rule: %v", name, err)
			}
		}
	}) {
		return
	}
	if !t.Run("a repeating meeting is made in its zone and its guests mailed an invitation that repeats, a whole series moves, one occurrence is cancelled and a meeting cancelled tells its guests", func(t *testing.T) {
		sent := len(f.smtp.Received())
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Standing", "start": "2026-12-01T10:00:00",
			"zone": sthlm, "repeat": "weekly, 3 times", "guests": "bo@example.org"}, "")
		if asked, _ := askOf[meetingReport](f, "calendar.create_meeting", map[string]string{"title": "Standing", "start": "2026-12-01T10:00:00",
			"zone": sthlm, "repeat": "weekly, 3 times", "guests": "bo@example.org"}); !asked.Repeats {
			t.Errorf("the question %+v", asked)
		}
		f.env.SendChanges(t)
		mails := f.smtp.Received()
		if !slices.ContainsFunc(mails[sent:], func(m smtpserver.Message) bool {
			return strings.Contains(unfolded(calendarPart(t, string(m.Data))), "RRULE:")
		}) {
			t.Errorf("mailed %d, none an invitation that repeats", len(mails)-sent)
		}
		if _, err := f.run("calendar.update_meeting", map[string]string{"id": a.Event.ID, "start": "2026-12-01T14:00:00"}); err != nil {
			t.Fatal(err)
		}
		got := f.starts(a.Event.ID, "2026-12-01", "2026-12-31")
		if len(got) != 3 {
			t.Fatalf("occurrences %v", got)
		}
		for _, at := range got {
			if at.Hour() != 14 {
				t.Errorf("occurrence %v", at)
			}
		}
		var weekly []calendarcmd.Event
		for _, e := range f.every(map[string]string{"to": "2026-11-23"}) {
			if e.Title == "Weekly" {
				weekly = append(weekly, e)
			}
		}
		before := len(f.smtp.Received())
		if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": weekly[1].ID, "occurrence": weekly[1].Occurrence}); err != nil {
			t.Fatal(err)
		}
		f.env.SendChanges(t)
		if ics := f.serverObject("UID:s"); !strings.Contains(ics, "EXDATE") || len(f.smtp.Received()) <= before {
			t.Errorf("on the server %q, %d mails", ics, len(f.smtp.Received())-before)
		}
		if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": a.Event.ID}); err != nil {
			t.Fatal(err)
		}
		if got := f.starts(a.Event.ID, "2026-12-01", "2026-12-31"); len(got) != 0 {
			t.Errorf("still shown %v", got)
		}
		f.env.SendChanges(t)
		if got := f.mailed()["bo@example.org"]; got[len(got)-1] != "CANCEL" {
			t.Errorf("mailed %v", got)
		}
	}) {
		return
	}
	if !t.Run("a guest's reply is shown only from a guest of the owner's meeting, and a proposal is accepted, moving the meeting, or declined", func(t *testing.T) {
		for uid, shown := range map[uint32]bool{reply: true, stranger: false} {
			if inv := f.card(uid); inv.Method != "reply" || inv.Shown != shown || inv.CanAnswer {
				t.Errorf("reply %d: %+v", uid, inv)
			}
		}
		own := f.only("Offsite")
		f.imap.Deliver(counterMail("COUNTER", "bo@example.org", "m1"), "INBOX")
		f.env.Sync(t)
		read, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": own.ID}, "")
		if len(read.Event.Proposals) != 1 || read.Event.Proposals[0].Guest != "bo@example.org" || !read.Event.CanForward {
			t.Fatalf("proposals %+v", read.Event)
		}
		if _, err := f.runAs(true, "calendar.decline_proposal", map[string]string{"id": own.ID, "guest": "bo@example.org"}, ""); err == nil {
			t.Fatal("declined under the drafts rule")
		}
		moved, _ := answer[calendarcmd.EventAnswer](f, "calendar.accept_proposal", map[string]string{"id": own.ID, "guest": "bo@example.org"}, "")
		if want := now.Add(48 * time.Hour).Format(time.RFC3339); moved.Event.Start != want || len(moved.Event.Proposals) != 0 {
			t.Errorf("moved %+v", moved.Event)
		}
		review := f.only("Review")
		f.imap.Deliver(counterMail("COUNTER", "bo@example.org", "own@example.org"), "INBOX")
		f.env.Sync(t)
		if _, err := f.run("calendar.decline_proposal", map[string]string{"id": review.ID, "guest": "bo@example.org"}); err != nil {
			t.Fatal(err)
		}
		f.env.SendChanges(t)
		if got := f.mailed()["bo@example.org"]; !slices.Contains(got, "DECLINECOUNTER") {
			t.Errorf("mailed %v", got)
		}
		fwd, _ := answer[calendarcmd.EventAnswer](f, "calendar.forward", map[string]string{"id": own.ID, "to": "dan@example.org", "comment": "Join us"}, "")
		if !slices.ContainsFunc(fwd.Event.Attendees, func(a calendarcmd.Attendee) bool { return a.Email == "dan@example.org" }) {
			t.Errorf("attendees %+v", fwd.Event.Attendees)
		}
		inv := f.only("Kickoff").ID
		start := now.Add(72 * time.Hour)
		if _, err := f.run("calendar.propose", map[string]string{"id": inv, "start": start.Format(time.RFC3339), "end": start.Add(time.Hour).Format(time.RFC3339), "answer": "tentative", "comment": "Thursday works better."}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run("calendar.forward", map[string]string{"id": inv, "to": "cy@example.org", "comment": "FYI"}); err != nil {
			t.Fatal(err)
		}
		f.env.SendChanges(t)
		got := f.mailed()
		if methods := got[organizer]; !slices.Contains(methods, "COUNTER") || !slices.Contains(methods, "REPLY") {
			t.Errorf("mailed to the organiser %v", methods)
		}
		if !slices.Contains(got["cy@example.org"], "REQUEST") || !slices.Contains(got["dan@example.org"], "REQUEST") {
			t.Errorf("forwarded %v", got)
		}
		read, _ = answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": inv}, "")
		if read.Event.OwnProposal == nil || read.Event.OwnProposal.Start != start.Format(time.RFC3339) || read.Event.Response != "tentative" {
			t.Errorf("own proposal %+v, %q", read.Event.OwnProposal, read.Event.Response)
		}
	}) {
		return
	}
	if !t.Run("an invitation in a message is read for its card, answering changes it, and a message with none has none", func(t *testing.T) {
		inv := f.card(invited)
		if inv.Method != "request" || !inv.Shown || !inv.CanAnswer || inv.Outdated || inv.Event == nil || inv.Event.Title != "Planning" {
			t.Fatalf("invitation %+v", inv)
		}
		plain := f.imap.Deliver([]byte("From: bo@example.org\r\nTo: "+imapserver.User+"\r\nSubject: Hej\r\nDate: Thu, 19 Nov 2026 07:00:00 +0000\r\n\r\nHej\r\n"), "INBOX")
		f.env.Sync(t)
		if _, err := f.run("calendar.invitation", map[string]string{"message": f.inboxMessage(plain)}); code(err) != protocol.CodeNotFound {
			t.Errorf("a plain message: %v", err)
		}
		if _, err := f.run("calendar.retry_reply", map[string]string{"id": f.only("Kickoff").ID}); err != nil {
			t.Errorf("a retry with nothing failed: %v", err)
		}
		cancel := f.imap.Deliver(iMIPMail(mailedICS("CANCEL", "CANCELLED", 1), "CANCEL"), "INBOX")
		f.env.Sync(t)
		c := f.card(cancel)
		if c.Method != "cancel" || !c.Shown || !c.CanRemove || c.CanAnswer || c.Event == nil {
			t.Fatalf("cancellation %+v", c)
		}
		if _, err := f.run("calendar.remove_cancelled", map[string]string{"id": c.Event.ID}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run("calendar.remove_cancelled", map[string]string{"id": c.Event.ID}); code(err) != protocol.CodeNotFound {
			t.Errorf("removed twice: %v", err)
		}
		for _, name := range []string{"calendar.remove_cancelled", "calendar.retry_reply"} {
			if got := f.accountsOf(name, map[string]string{"id": f.only("Lunch").ID}); !slices.Equal(got, []model.AccountID{f.account.ID}) {
				t.Errorf("%s gates %v", name, got)
			}
		}
	}) {
		return
	}
	t.Run("an invitation the calendar does not hold yet waits for it, a cancellation does not, and a lookup of an untaken message asks for it to be taken", func(t *testing.T) {
		g := newFixture(t)
		g.caldav.StopAutoScheduling()
		g.caldav.RemoveCalendar(g.work)
		waiting := g.imap.Deliver(iMIPMail(mailedICS("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
		cancelled := g.imap.Deliver(iMIPMail(mailedICS("CANCEL", "CANCELLED", 1), "CANCEL"), "INBOX")
		g.connect()
		g.env.Sync(t)
		if inv := g.card(waiting); !inv.WaitsForCalendar || inv.Event != nil || inv.CanAnswer || inv.Title != "Planning" {
			t.Errorf("invitation %+v", inv)
		}
		if inv := g.card(cancelled); inv.Method != "cancel" || inv.WaitsForCalendar {
			t.Errorf("cancellation %+v", inv)
		}
		h := newFixture(t)
		h.caldav.StopAutoScheduling()
		h.connect()
		uid := h.imap.Deliver(iMIPMail(mailedICS("REQUEST", "CONFIRMED", 0), "REQUEST"), "INBOX")
		first := model.MessageID(1)
		h.kicks.onTake = func() { h.env.Sync(t) }
		a, _ := answer[calendarcmd.InvitationAnswer](h, "calendar.invitation", map[string]string{"message": first.Wire()}, "")
		if got := h.inboxMessage(uid); got != first.Wire() || len(h.kicks.taken) != 1 || a.Invitation.Method != "request" {
			t.Fatalf("the invitation is %s, asked for %v, %+v", got, h.kicks.taken, a.Invitation)
		}
		h.kicks.onTake = nil
		if _, err := h.run("calendar.invitation", map[string]string{"message": first.Wire()}); err != nil || len(h.kicks.taken) != 1 {
			t.Errorf("a message with a record was asked for again: %v %v", err, h.kicks.taken)
		}
	})
}
