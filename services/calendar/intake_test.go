// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The intake of invitations from mail: an invitation goes in the calendar at once, an update or a
// cancellation changes the event it is about. Only the ORGANIZER may change the calendar, never
// from Junk, and only for an invitation that names the account as an attendee.

type inviteText struct {
	uid, method, stamp, title, from, partstat, recurrenceID, rule, start, end, status string
	sequence                                                                          int
	hours                                                                             float64
	attendees                                                                         []string
}

// invite is a synthetic iTIP object: one VEVENT hours after the tests' clock, an hour long.
func invite(o inviteText) string {
	if o.uid == "" {
		o.uid = "inv1@example.org"
	}
	if o.method == "" {
		o.method = "REQUEST"
	}
	if o.hours == 0 {
		o.hours = 24
	}
	if o.stamp == "" {
		o.stamp = "20261101T080000Z"
	}
	if o.title == "" {
		o.title = "Planning"
	}
	if o.from == "" {
		o.from = organizer
	}
	if o.attendees == nil {
		o.attendees = []string{own}
	}
	if o.partstat == "" {
		o.partstat = "NEEDS-ACTION"
	}
	at := syncNow.Add(time.Duration(o.hours * float64(time.Hour)))
	if o.start == "" {
		o.start = "DTSTART:" + utcText(at)
	}
	if o.end == "" {
		o.end = "DTEND:" + utcText(at.Add(time.Hour))
	}
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + o.method, "BEGIN:VEVENT",
		"UID:" + o.uid, "DTSTAMP:" + o.stamp, "SEQUENCE:" + strconv.Itoa(o.sequence), o.start, o.end,
		"SUMMARY:" + o.title, "ORGANIZER;CN=Org:mailto:" + o.from}
	if o.recurrenceID != "" {
		lines = append(lines, o.recurrenceID)
	}
	if o.rule != "" {
		lines = append(lines, "RRULE:"+o.rule)
	}
	if o.status != "" {
		lines = append(lines, "STATUS:"+o.status)
	}
	for _, a := range o.attendees {
		lines = append(lines, "ATTENDEE;PARTSTAT="+o.partstat+";RSVP=TRUE:mailto:"+a)
	}
	return icsText(append(lines, "END:VEVENT", "END:VCALENDAR"))
}

type mailText struct{ method, from, subject, date string }

func inviteMail(ics string, o mailText) []byte {
	if o.method == "" {
		o.method = "REQUEST"
	}
	if o.from == "" {
		o.from = organizer
	}
	if o.subject == "" {
		o.subject = "Invitation: Planning"
	}
	return iMIPMail(ics, o.method, o.from, o.subject, o.date)
}

// asHeld is an iTIP object as a calendar object: without its METHOD.
func asHeld(ics string) string { return strings.Replace(ics, "METHOD:REQUEST\r\n", "", 1) }

// serverHolds puts the invitation as the server holds it in cal, and syncs it in.
func (h *meetHarness) serverHolds(ics string) {
	h.t.Helper()
	h.caldav.PutEvent(asHeld(ics), "inv1@example.org", h.work())
	h.sync()
}

func (h *meetHarness) serverCopy() string {
	return h.serverObjects(h.work())["inv1@example.org"]
}

func at(hours float64) time.Time { return syncNow.Add(time.Duration(hours * float64(time.Hour))) }

func TestAnOutsideInvitationAppearsTentativeAtOnce(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	// In the calendar at once, striped, before the server has it.
	e := h.onlyEvent()
	expect(t, e.IsTentative, "not tentative")
	equal(t, e.Occurrence.Details.Title, "Planning", "title")
	expect(t, h.applied(row), "not applied")
	// The calendar's queue sends it to the account's calendar.
	h.runChanges()
	var uids []string
	for _, s := range h.serverSeriesIn() {
		uids = append(uids, s.UID)
	}
	equal(t, uids, []string{"inv1@example.org"}, "on the server")
	equal(t, len(h.events()), 1, "events")
}

func (h *meetHarness) serverSeriesIn() []model.EventSeries {
	var out []model.EventSeries
	for _, text := range h.serverObjects(h.work()) {
		c, err := ical.Read([]byte(text))
		h.must(err)
		out = append(out, Series(c)...)
	}
	return out
}

func TestTheServersCopyAndTheMailGiveOneEvent(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	equal(t, len(h.events()), 1, "events")
	equal(t, h.pending(), 0, "pending")
	puts := h.puts()
	h.runChanges()
	equal(t, h.puts(), puts, "puts")
}

func TestTheSameMailTwiceIsAppliedOnce(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	first := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	second := h.receive(inviteMail(invite(inviteText{}), mailText{}), "Archive")
	equal(t, len(h.events()), 1, "events")
	pending := h.pendingChanges()
	equal(t, len(pending), 1, "pending")
	equal(t, len(pending[0].Edits), 1, "edits")
	expect(t, h.applied(first) && h.applied(second), "not both applied")
}

func TestAnUpdateMovesTheMeeting(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	h.runChanges()
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	e := h.onlyEvent()
	equal(t, e.Occurrence.Start, at(48), "start")
	expect(t, e.IsTentative, "not tentative")
}

func TestAnUpdateThatArrivesWithASyncOfTheInboxIsTakenInUnopened(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	h.runChanges()
	h.imap.Deliver(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	syncer := h.mailSyncer()
	inbox := h.folder(model.FolderInbox).ID
	h.must(syncer.SyncFolder(h.ctx, inbox))
	h.must(syncer.FetchNewInvitations(h.ctx, inbox))
	h.must(h.calendarSyncer().RetakeInvitations(h.ctx, 100, true))
	equal(t, h.onlyEvent().Occurrence.Start, at(48), "the meeting did not move")
}

func TestAnUpdateRecordsWhetherTheTimeMoved(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	first := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	h.runChanges()
	moved := h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	renamed := h.receive(inviteMail(invite(inviteText{sequence: 2, hours: 48, stamp: "20261103T080000Z", title: "Planning 2"}), mailText{}), "INBOX")
	state, _ := h.invitation(first)
	expect(t, state.TimeMoved == nil, "the first moved %v", state.TimeMoved)
	state, _ = h.invitation(moved)
	expect(t, state.TimeMoved != nil && *state.TimeMoved, "the move did not move")
	state, _ = h.invitation(renamed)
	expect(t, state.TimeMoved != nil && !*state.TimeMoved, "the rename moved")
}

func TestAnUpdateTheServerAppliedFirstIsStillAnUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	first := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	state, _ := h.invitation(first)
	expect(t, !state.IsUpdate, "the first is an update")
	// The server put the organiser's second version in the calendar before its mail came.
	h.serverHolds(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}))
	update := h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	state, _ = h.invitation(update)
	expect(t, state.IsUpdate, "not an update")
	expect(t, state.TimeMoved == nil, "time moved %v", state.TimeMoved)
	equal(t, state.Title, "Planning", "title")
}

func TestAFirstInvitationAfterTheOrganisersEditsIsNoUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	// Edited twice before it was sent: the server holds it at SEQUENCE 2, the mail says the same.
	h.serverHolds(invite(inviteText{sequence: 2}))
	first := h.receive(inviteMail(invite(inviteText{sequence: 2}), mailText{}), "INBOX")
	state, _ := h.invitation(first)
	expect(t, !state.IsUpdate, "an update")
}

// weeklyHeld is a weekly series held in UTC, half an hour each Tuesday at 08:00Z from 10 November.
var weeklyHeld = icsText([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT",
	"UID:w1@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:0", "DTSTART:20261110T080000Z", "DTEND:20261110T083000Z",
	"RRULE:FREQ=WEEKLY", "SUMMARY:Weekly", "ORGANIZER:mailto:" + organizer,
	"ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + own, "END:VEVENT", "END:VCALENDAR"})

// occurrenceRequest is the organiser's REQUEST for the 17 November occurrence alone, named in UTC,
// its times in Stockholm.
func occurrenceRequest(end string) string {
	return icsText([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REQUEST", "BEGIN:VEVENT",
		"UID:w1@example.org", "DTSTAMP:20261105T080000Z", "SEQUENCE:1", "RECURRENCE-ID:20261117T080000Z",
		"DTSTART;TZID=Europe/Stockholm:20261117T090000", "DTEND;TZID=Europe/Stockholm:" + end,
		"SUMMARY:Weekly", "ORGANIZER:mailto:" + organizer, "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:" + own,
		"END:VEVENT", "END:VCALENDAR"})
}

func TestANewOccurrenceIsComparedByInstantAndLength(t *testing.T) {
	held, err := ical.Read([]byte(weeklyHeld))
	if err != nil {
		t.Fatal(err)
	}
	message := func(text string) ical.ITIPMessage {
		m, ok := ical.ReadITIP([]byte(text), "REQUEST")
		if !ok {
			t.Fatal("unreadable")
		}
		return m
	}
	// The same instant written another way, and the series' half hour: not moved.
	expect(t, !movesTime(message(occurrenceRequest("20261117T093000")), held), "moved")
	// The same start, an hour long: moved.
	expect(t, movesTime(message(occurrenceRequest("20261117T100000")), held), "not moved")
}

func TestAnOlderUpdateIsIgnored(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	h.runChanges()
	h.receive(inviteMail(invite(inviteText{sequence: 2, hours: 48, stamp: "20261103T080000Z"}), mailText{}), "INBOX")
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 72, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	equal(t, h.onlyEvent().Occurrence.Start, at(48), "start")
}

func cancelText(o inviteText) string {
	o.method, o.status = "CANCEL", "CANCELLED"
	return invite(o)
}

func TestACancelMarksTheMeetingCancelled(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	cancel := h.receive(inviteMail(cancelText(inviteText{sequence: 1}), mailText{method: "CANCEL"}), "INBOX")
	expect(t, h.onlyEvent().IsCancelled, "not cancelled")
	expect(t, h.applied(cancel), "not applied")
}

func TestACancelFromAnotherSenderChangesNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	cancel := h.receive(inviteMail(cancelText(inviteText{sequence: 1}), mailText{method: "CANCEL", from: "eve@example.org"}), "INBOX")
	expect(t, !h.onlyEvent().IsCancelled, "cancelled")
	expect(t, !h.applied(cancel), "applied")
}

func TestAnInvitationInJunkIsNotAdded(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "Junk")
	equal(t, len(h.events()), 0, "events")
	equal(t, h.pending(), 0, "pending")
	state, ok := h.invitation(row)
	expect(t, ok && !state.WasApplied, "applied")
	// Nothing answers it either.
	h.round()
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.serverObjects(h.work())), 0, "objects")
}

// Not junk: the owner moves it to the Inbox, and the meeting goes in the calendar with the move.
func TestAnInvitationMovedOutOfJunkIsAdded(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "Junk")
	equal(t, len(h.events()), 0, "events")
	_, err := h.store.Enqueue(h.ctx, model.Move(row.ID, model.FolderInbox))
	h.must(err)
	h.must(h.calendarSyncer().RetakeInvitations(h.ctx, 100, false))
	expect(t, h.applied(row), "not applied")
	equal(t, len(h.events()), 1, "events")
	h.runChanges()
	equal(t, len(h.serverSeriesIn()), 1, "on the server")
}

// The meeting was called off while its invitation sat in Junk: Not junk does not bring it back.
func TestAnInvitationMovedOutOfJunkAfterItsCancellationStaysOut(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "Junk")
	h.receive(inviteMail(cancelText(inviteText{sequence: 1, stamp: "20261102T080000Z"}),
		mailText{method: "CANCEL", date: "Fri, 06 Nov 2026 10:00:00 +0000"}), "INBOX")
	_, err := h.store.Enqueue(h.ctx, model.Move(row.ID, model.FolderInbox))
	h.must(err)
	h.must(h.calendarSyncer().RetakeInvitations(h.ctx, 100, false))
	expect(t, h.recorded(row), "not taken again")
	h.runChanges()
	equal(t, len(h.events()), 0, "events")
	expect(t, !h.applied(row), "applied")
	equal(t, len(h.serverObjects(h.work())), 0, "objects")
}

func TestAForwardedInvitationWithoutTheOwnAttendeeIsNotAdded(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{attendees: []string{"bo@example.org"}}), mailText{}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	expect(t, !h.applied(row), "applied")
}

func TestAnOccurrenceInvitationAddsOneOccurrence(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	start := syncNow.Add(7 * 24 * time.Hour)
	h.receive(inviteMail(invite(inviteText{uid: "weekly@example.org", recurrenceID: "RECURRENCE-ID:" + utcText(start),
		start: "DTSTART:" + utcText(start), end: "DTEND:" + utcText(start.Add(time.Hour))}), mailText{}), "INBOX")
	all := h.occurrences(syncNow.AddDate(0, 0, -400), syncNow.AddDate(0, 0, 800))
	equal(t, len(all), 1, "occurrences")
	equal(t, all[0].Occurrence.Start, start, "start")
}

func TestAnInvitationGoesToThisAccountsCalendar(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Archive", readOnly: true}, {name: "Work"}}})
	other := model.NewAccount(model.NewAccountID(), "other@example.org", h.account.IMAP, h.account.SMTP)
	other.CalDAV = "http://127.0.0.1:1/"
	h.must(h.store.SaveAccount(h.ctx, other))
	h.must(h.store.ReplaceCalendars(h.ctx, other.ID, []store.CalendarListing{{Href: "/other/home/", Name: "Home"}}))
	home, err := h.store.Calendars(h.ctx, other.ID)
	h.must(err)
	h.must(h.store.SetDefaultCalendar(h.ctx, home[0].ID))
	h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	var work model.CalendarID
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range all {
		if c.Name == "Work" {
			work = c.ID
		}
	}
	equal(t, h.onlyEvent().CalendarID, work, "calendar")
}

func TestAReplyIsRecordedOnly(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	reply := invite(inviteText{method: "REPLY", from: own, attendees: []string{"bo@example.org"}, partstat: "ACCEPTED"})
	row := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "bo@example.org"}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	equal(t, h.pending(), 0, "pending")
	state, ok := h.invitation(row)
	if !ok {
		t.Fatal("not recorded")
	}
	equal(t, state.Method, model.MethodReply, "method")
	expect(t, state.Reply != nil && state.Reply.Email == "bo@example.org" && state.Reply.Response == model.ResponseAccepted,
		"reply %+v", state.Reply)
}

func TestAReplyFromSomeoneElseNamesNoOne(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	reply := invite(inviteText{method: "REPLY", from: own, attendees: []string{"bo@example.org"}, partstat: "ACCEPTED"})
	row := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "eve@example.org"}), "INBOX")
	state, _ := h.invitation(row)
	expect(t, state.Reply == nil, "reply %+v", state.Reply)
}

func TestAReplyInJunkNamesNoOne(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	reply := invite(inviteText{method: "REPLY", from: own, attendees: []string{"bo@example.org"}, partstat: "ACCEPTED"})
	row := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "bo@example.org"}), "Junk")
	state, _ := h.invitation(row)
	expect(t, state.Reply == nil, "reply %+v", state.Reply)
}

func TestARecurrenceIDInTZIDAndUTCFormMatch(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	// A weekly series from Tuesday 10 November, 10:00 in Stockholm (09:00 UTC), with the second
	// occurrence moved; then an update of that occurrence naming it in UTC.
	series := strings.Replace(invite(inviteText{uid: "zoned@example.org", start: "DTSTART;TZID=Europe/Stockholm:20261110T100000",
		end: "DTEND;TZID=Europe/Stockholm:20261110T110000"}), "END:VEVENT\r\nEND:VCALENDAR", "RRULE:FREQ=WEEKLY;COUNT=4\r\nEND:VEVENT", 1) +
		icsText([]string{"BEGIN:VEVENT", "UID:zoned@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:0",
			"RECURRENCE-ID;TZID=Europe/Stockholm:20261117T100000",
			"DTSTART;TZID=Europe/Stockholm:20261117T120000", "DTEND;TZID=Europe/Stockholm:20261117T130000",
			"SUMMARY:Planning (moved)", "ORGANIZER;CN=Org:mailto:" + organizer,
			"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + own, "END:VEVENT", "END:VCALENDAR"})
	h.receive(inviteMail(series, mailText{}), "INBOX")
	update := invite(inviteText{uid: "zoned@example.org", sequence: 1, stamp: "20261102T080000Z", title: "Planning (moved again)",
		recurrenceID: "RECURRENCE-ID:20261117T090000Z", start: "DTSTART:20261117T140000Z", end: "DTEND:20261117T150000Z"})
	h.receive(inviteMail(update, mailText{}), "INBOX")
	held := h.series(h.onlyEvent().ID)
	equal(t, len(held.Overrides), 1, "overrides")
	equal(t, held.Overrides[0].Details.Title, "Planning (moved again)", "title")
	equal(t, len(h.occurrences(syncNow.AddDate(0, 0, -400), syncNow.AddDate(0, 0, 800))), 4, "occurrences")
}

func TestAStoredObjectOfAnotherUIDIsLeftAlone(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	theirs := []byte(invite(inviteText{uid: "other@example.org", title: "Theirs"}))
	mine, err := EventFrom([]byte(invite(inviteText{title: "Held"})))
	h.must(err)
	_, err = h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: all[0].ID, Href: "/calendars/c1/x.ics", ETag: "1",
		ICS: theirs, Series: mine}, Window(syncNow, syncZone))
	h.must(err)
	h.receive(inviteMail(invite(inviteText{sequence: 1, stamp: "20261102T080000Z", title: "Changed"}), mailText{}), "INBOX")
	equal(t, h.onlyEvent().Occurrence.Details.Title, "Held", "title")
}

func TestAnAccountWithCalendarsOffRecordsOnly(t *testing.T) {
	h := withMeetings(t, meetOptions{calDAVOff: true})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	equal(t, h.pending(), 0, "pending")
	expect(t, h.recorded(row), "not recorded")
	expect(t, !h.applied(row), "applied")
}

func TestAFailedIntakeIsTakenLater(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	// The store refuses the invitation's event once.
	side, err := sql.Open("sqlite", "file:"+h.path)
	h.must(err)
	defer side.Close()
	_, err = side.ExecContext(context.Background(), `CREATE TRIGGER refuse BEFORE INSERT ON event WHEN NEW.uid = 'inv1@example.org'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	h.must(err)
	h.imap.Deliver(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	syncer := h.mailSyncer()
	inbox := h.folder(model.FolderInbox).ID
	h.must(syncer.SyncFolder(h.ctx, inbox))
	h.must(syncer.FetchNewInvitations(h.ctx, inbox))
	cal := h.calendarSyncer()
	expect(t, cal.RetakeInvitations(h.ctx, 100, true) != nil, "the store's refusal went unsaid")
	row := h.rows(model.FolderInbox)[0]
	expect(t, row.HasBody, "no body")
	expect(t, !h.recorded(row), "recorded")
	equal(t, len(h.events()), 0, "events")

	_, err = side.ExecContext(context.Background(), `DROP TRIGGER refuse`)
	h.must(err)
	h.must(cal.RetakeInvitations(h.ctx, 100, true))
	equal(t, len(h.events()), 1, "events")
	expect(t, h.applied(row), "not applied")
}

func TestASecondChangeFromMailBuildsOnTheFirst(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{rule: "FREQ=WEEKLY;COUNT=4"}))
	second := syncNow.Add(8 * 24 * time.Hour)
	third := syncNow.Add(15 * 24 * time.Hour)
	cancel := cancelText(inviteText{sequence: 1, recurrenceID: "RECURRENCE-ID:" + utcText(second),
		start: "DTSTART:" + utcText(second), end: "DTEND:" + utcText(second.Add(time.Hour))})
	moved := invite(inviteText{sequence: 1, title: "Planning (moved)", recurrenceID: "RECURRENCE-ID:" + utcText(third),
		start: "DTSTART:" + utcText(third.Add(2*time.Hour)), end: "DTEND:" + utcText(third.Add(3*time.Hour))})
	// One batch, the cancellation newest: taken oldest first whatever order it came in.
	h.deliverAndTake(inviteMail(cancel, mailText{method: "CANCEL", date: "Thu, 05 Nov 2026 10:00:00 +0000"}),
		inviteMail(moved, mailText{date: "Thu, 05 Nov 2026 09:00:00 +0000"}))
	held := h.occurrences(syncNow.AddDate(0, 0, -400), syncNow.AddDate(0, 0, 800))
	// A cancelled occurrence is held as such and not shown.
	equal(t, len(held), 3, "occurrences")
	for _, o := range held {
		expect(t, !o.Occurrence.Start.Equal(second), "the cancelled occurrence is shown")
		if o.Occurrence.Details.Title == "Planning (moved)" {
			equal(t, o.Occurrence.Start, third.Add(2*time.Hour), "moved start")
		}
	}
	var cancelled []string
	for _, o := range h.series(held[0].ID).Overrides {
		if o.Details.Status == model.StatusCancelled {
			cancelled = append(cancelled, utcText(time.Unix(o.RecurrenceID.UTC, 0)))
		}
	}
	equal(t, cancelled, []string{utcText(second)}, "cancelled")
}

func TestAnEventBeyondTheWindowGetsTheUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.receive(inviteMail(invite(inviteText{hours: 3 * 365 * 24}), mailText{}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	update := h.receive(inviteMail(invite(inviteText{sequence: 1, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	equal(t, h.onlyEvent().Occurrence.Start, at(24), "start")
	expect(t, h.applied(update), "not applied")
	equal(t, len(h.pendingChanges()), 1, "pending")
}

func TestANewRequestFromASpoofedSenderIsNotAdded(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{from: "eve@example.org"}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	equal(t, h.pending(), 0, "pending")
	expect(t, !h.applied(row), "applied")
}

func TestAnOversizedCalendarPartAddsNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	big := strings.Replace(invite(inviteText{}), "SUMMARY:Planning", "SUMMARY:Planning\r\nDESCRIPTION:"+strings.Repeat("a", 600_000), 1)
	row := h.receive(inviteMail(big, mailText{}), "INBOX")
	held, err := h.store.Message(h.ctx, row.ID)
	h.must(err)
	expect(t, held.HasBody, "no body")
	equal(t, len(h.events()), 0, "events")
	equal(t, h.pending(), 0, "pending")
	expect(t, !h.recorded(row), "recorded")
}

// awaitCalendars adds Work, then syncs the calendars and takes the invitations waiting for them,
// as the coordinator does after a calendar sync.
func (h *meetHarness) awaitCalendars() {
	h.t.Helper()
	h.urls = append(h.urls, h.caldav.AddCalendar("Work", davserver.Calendar{}))
	h.sync()
	h.must(h.calendarSyncer().RetakeInvitations(h.ctx, 100, true))
}

func TestAnInvitationWaitsForTheCalendarList(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{}})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	equal(t, len(h.events()), 0, "events")
	expect(t, !h.recorded(row), "recorded")
	expect(t, !h.applied(row), "applied")
	h.awaitCalendars()
	equal(t, len(h.events()), 1, "events")
	expect(t, h.applied(row), "not applied")
	h.sync()
	h.must(h.calendarSyncer().RetakeInvitations(h.ctx, 100, true))
	equal(t, len(h.events()), 1, "events")
}

func TestAHeaderResyncKeepsTheInvitationFlag(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{}})
	row := h.receive(inviteMail(invite(inviteText{}), mailText{}), "INBOX")
	held, err := h.store.Message(h.ctx, row.ID)
	h.must(err)
	expect(t, held.IsInvitation, "not an invitation")
	held.IsInvitation = false
	_, err = h.store.UpsertMessages(h.ctx, held.Folder, []model.MessageRow{held})
	h.must(err)
	again, err := h.store.Message(h.ctx, row.ID)
	h.must(err)
	expect(t, again.IsInvitation, "the flag went")
	awaiting, err := h.store.InvitationsAwaitingIntake(h.ctx, h.account.ID, 10, true)
	h.must(err)
	equal(t, awaiting, []model.MessageID{row.ID}, "awaiting")
	h.awaitCalendars()
	equal(t, len(h.events()), 1, "events")
}

func TestUnreadableInvitationsDoNotCrowdOutAWaitingOne(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{}})
	real := h.receive(inviteMail(invite(inviteText{}), mailText{date: "Mon, 02 Nov 2026 10:00:00 +0000"}), "INBOX")
	var junk [][]byte
	for n := range 150 {
		junk = append(junk, inviteMail("not a calendar "+strconv.Itoa(n)+"\r\n", mailText{}))
	}
	rows := h.deliverAndTake(junk...)
	equal(t, len(rows), 151, "rows")
	awaiting, err := h.store.InvitationsAwaitingIntake(h.ctx, h.account.ID, 100, true)
	h.must(err)
	equal(t, awaiting, []model.MessageID{real.ID}, "awaiting")
	h.awaitCalendars()
	equal(t, len(h.events()), 1, "events")
	for _, r := range rows {
		if r.ID == real.ID {
			continue
		}
		expect(t, h.recorded(r), "an unreadable one is not recorded")
		_, ok := h.invitation(r)
		expect(t, !ok, "an unreadable one has a state")
	}
}

func TestACancelInTheSameBatchAsItsInvitationWins(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	rows := h.deliverAndTake(inviteMail(invite(inviteText{}), mailText{date: "Thu, 05 Nov 2026 09:00:00 +0000"}),
		inviteMail(cancelText(inviteText{sequence: 1}), mailText{method: "CANCEL", date: "Thu, 05 Nov 2026 10:00:00 +0000"}))
	equal(t, len(rows), 2, "rows")
	for _, r := range rows {
		expect(t, h.recorded(r), "not recorded")
	}
	equal(t, len(h.events()), 1, "events")
	for _, e := range h.events() {
		expect(t, e.IsCancelled, "not cancelled")
	}
}

// A co-attendee who knows the UID sends a change with herself as ORGANIZER and From.
func (h *meetHarness) spoofed(ics, method string) model.MessageRow {
	return h.receive(inviteMail(ics, mailText{method: method, from: "eve@example.org"}), "INBOX")
}

// answerGoesToTheRealOrganiser: the owner accepts; the copy the server answers from still names
// the organiser the calendar held, so the server's one reply goes there.
func (h *meetHarness) answerGoesToTheRealOrganiser() {
	h.t.Helper()
	h.respond(h.onlyEvent().ID, model.ResponseAccepted, true)
	h.sync()
	h.must(h.mailSyncer().RunActions(h.ctx))
	equal(h.t, len(h.smtp.Received()), 0, "mail sent")
	equal(h.t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	var organizers []string
	for _, line := range strings.Split(h.serverObject(h.work()), "\r\n") {
		if strings.HasPrefix(line, "ORGANIZER") {
			organizers = append(organizers, line)
		}
	}
	expect(h.t, len(organizers) > 0, "no ORGANIZER")
	for _, o := range organizers {
		expect(h.t, strings.HasSuffix(o, ":mailto:"+organizer), "organizer %q", o)
	}
}

func TestACancelWithASpoofedOrganiserChangesNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	both := []string{own, "eve@example.org"}
	h.receive(inviteMail(invite(inviteText{attendees: both}), mailText{}), "INBOX")
	h.runChanges()
	row := h.spoofed(cancelText(inviteText{sequence: 1, stamp: "20261102T080000Z", from: "eve@example.org", attendees: both}), "CANCEL")
	e := h.onlyEvent()
	expect(t, !e.IsCancelled, "cancelled")
	equal(t, lead(h.series(e.ID)).Organizer, organizer, "organizer")
	expect(t, !h.applied(row), "applied")
	h.answerGoesToTheRealOrganiser()
}

func lead(s model.EventSeries) model.EventDetails {
	if d, ok := leadOf(s); ok {
		return d
	}
	return model.EventDetails{}
}

func TestARequestWithASpoofedOrganiserChangesNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	both := []string{own, "eve@example.org"}
	h.receive(inviteMail(invite(inviteText{attendees: both}), mailText{}), "INBOX")
	h.runChanges()
	row := h.spoofed(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z", title: "Hijacked",
		from: "eve@example.org", attendees: both}), "REQUEST")
	e := h.onlyEvent()
	equal(t, e.Occurrence.Details.Title, "Planning", "title")
	equal(t, e.Occurrence.Start, at(24), "start")
	equal(t, lead(h.series(e.ID)).Organizer, organizer, "organizer")
	expect(t, !h.applied(row), "applied")
	h.answerGoesToTheRealOrganiser()
}

func TestASpoofedRequestNeverMakesALaterOneAnUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	// A REQUEST in the organiser's name from someone else, never applied; then the organiser's own.
	h.spoofed(invite(inviteText{}), "REQUEST")
	first := h.receive(inviteMail(invite(inviteText{sequence: 1}), mailText{}), "INBOX")
	state, _ := h.invitation(first)
	expect(t, state.WasApplied, "not applied")
	expect(t, !state.IsUpdate, "an update")
}

// The organiser's changes from mail reach the server copy (RFC 6638 › 3.2.2.2).

var (
	movedStart = "DTSTART:" + utcText(at(48))
	keptStart  = "DTSTART:" + utcText(at(24))
)

func TestAnOrganisersUpdateByMailIsWrittenToTheServerCopy(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	h.runChanges()
	copyText := h.serverCopy()
	expect(t, strings.Contains(copyText, movedStart), "not moved on the server")
	expect(t, strings.Contains(copyText, "SEQUENCE:1"), "the sequence is not the update's")
	equal(t, h.eventObject(h.onlyEvent().ID), copyText, "the event's object")
	equal(t, h.pending(), 0, "pending")
}

func TestAnOrganisersCancellationByMailIsWrittenToTheServerCopy(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(cancelText(inviteText{sequence: 1}), mailText{method: "CANCEL"}), "INBOX")
	h.runChanges()
	expect(t, strings.Contains(h.serverCopy(), "STATUS:CANCELLED"), "not cancelled on the server")
	expect(t, h.onlyEvent().IsCancelled, "not cancelled")
}

func TestAnUpdateTheServerAppliedItselfIsNotWrittenAgain(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	// The organiser is on the same server: it applied the update itself (RFC 6638 › 4.1).
	applied := asHeld(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}))
	h.caldav.PutEvent(applied, "inv1@example.org", h.work())
	puts := h.puts()
	h.runChanges()
	equal(t, h.puts(), puts+1, "puts")
	h.sync()
	equal(t, h.serverCopy(), applied, "the server's copy")
	equal(t, h.pending(), 0, "pending")
	e := h.onlyEvent()
	expect(t, e.Conflict == nil, "a conflict")
	equal(t, e.Occurrence.Start, at(48), "start")
}

func TestAnUpdateAndAQueuedAnswerGoAsOnePut(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.respond(h.onlyEvent().ID, model.ResponseAccepted, true)
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	puts := h.puts()
	h.runChanges()
	equal(t, h.puts(), puts+1, "puts")
	copyText := h.serverCopy()
	expect(t, strings.Contains(copyText, movedStart), "not moved on the server")
	equal(t, davserver.OwnPartstats(copyText, own), []string{"ACCEPTED"}, "partstats")
}

func TestARefusedUpdateStaysOnThePhoneAndTheAnswerStillReachesTheServer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.caldav.RefuseAttendeeChanges()
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	puts := h.puts()
	h.runChanges()
	equal(t, h.puts(), puts+1, "puts: the refused one alone")
	equal(t, h.pending(), 0, "pending")
	e := h.onlyEvent()
	expect(t, e.Conflict == nil, "a conflict")
	equal(t, e.Occurrence.Start, at(48), "start")
	expect(t, !e.ChangeFailed, "failed")
	h.respond(e.ID, model.ResponseAccepted, true)
	h.runChanges()
	copyText := h.serverCopy()
	expect(t, strings.Contains(copyText, keptStart), "the server's time went")
	equal(t, davserver.OwnPartstats(copyText, own), []string{"ACCEPTED"}, "partstats")
	h.sync()
	shown := h.onlyEvent()
	equal(t, shown.Occurrence.Start, at(48), "shown start")
	expect(t, !shown.ChangeFailed, "failed")
}

func TestAnAnswerGivenElsewhereSinceIsKeptUnderTheUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{sequence: 1, stamp: "20261102T080000Z", title: "Planning (agenda)"}), mailText{}), "INBOX")
	// Accepted on another device before the engine wrote the update.
	h.caldav.PutEvent(asHeld(invite(inviteText{partstat: "ACCEPTED"})), "inv1@example.org", h.work())
	h.runChanges()
	copyText := h.serverCopy()
	expect(t, strings.Contains(copyText, "SUMMARY:Planning (agenda)"), "the update is not on the server")
	equal(t, davserver.OwnPartstats(copyText, own), []string{"ACCEPTED"}, "partstats")
	equal(t, len(h.serverReplies()), 0, "server replies")
}

func TestTheAppsCopyStaysTheClientsToAnswerFromAfterAnUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	client := strings.Replace(invite(inviteText{}), "ORGANIZER;CN=Org:", "ORGANIZER;CN=Org;SCHEDULE-AGENT=CLIENT:", 1)
	h.serverHolds(client)
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	h.runChanges()
	copyText := h.serverCopy()
	expect(t, strings.Contains(copyText, movedStart), "not moved on the server")
	expect(t, strings.Contains(copyText, "SCHEDULE-AGENT=CLIENT"), "no longer the client's")
}

func TestAnUpdateInAReadOnlyCalendarIsShownAndNotWritten(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Shared", readOnly: true}}})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	equal(t, h.pending(), 0, "pending")
	e := h.onlyEvent()
	equal(t, e.Occurrence.Start, at(48), "start")
	expect(t, !e.ChangeFailed, "failed")
}

func TestAnUpdateRefusedForGoodStaysShownAndIsNotFailed(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.serverHolds(invite(inviteText{}))
	h.receive(inviteMail(invite(inviteText{sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
	// Shared read-only since the calendar was listed: the write is refused with a plain 403.
	h.caldav.MakeReadOnly(h.work())
	h.runChanges()
	equal(t, h.pending(), 0, "pending")
	e := h.onlyEvent()
	expect(t, !e.ChangeFailed, "failed")
	expect(t, e.Conflict == nil, "a conflict")
	equal(t, e.Occurrence.Start, at(48), "start")
	expect(t, strings.Contains(h.serverCopy(), keptStart), "the server's time went")
}
