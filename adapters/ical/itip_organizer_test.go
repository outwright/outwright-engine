// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightDAVTests/ITIPOrganizerTests.swift: who the app mails, and the
// REQUEST and CANCEL it mails them.

var organizerNow = time.Unix(1_794_000_000, 0)

type meetingShape struct {
	sequence       int
	guests         []string
	guestAgent     string
	override       bool
	overrideGuests []string
}

// meeting is the owner's own meeting, as the app writes it: the owner the ORGANIZER and an
// ATTENDEE too, two guests, an alarm of the owner's, and what a scheduling server adds.
func meeting(t *testing.T, s meetingShape) Component {
	t.Helper()
	if s.sequence == 0 {
		s.sequence = 1
	}
	if s.guests == nil {
		s.guests = []string{"bo@example.org", "cy@example.org"}
	}
	agent := ""
	if s.guestAgent != "" {
		agent = ";SCHEDULE-AGENT=" + s.guestAgent
	}
	seq := strconv.Itoa(s.sequence)
	lines := []string{
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Outwright//Outwright//EN",
		"BEGIN:VEVENT", "UID:m1@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:" + seq,
		"DTSTART:20261112T130000Z", "DTEND:20261112T140000Z", "SUMMARY:Review",
		"RRULE:FREQ=WEEKLY", "X-MOZ-LASTACK:20261101T080000Z",
		"ORGANIZER;CN=Me;SCHEDULE-STATUS=1.2;X-OWN=1:mailto:" + me,
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + me,
	}
	for _, g := range s.guests {
		lines = append(lines, "ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE;SCHEDULE-STATUS=1.2"+agent+":mailto:"+g)
	}
	lines = append(lines, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM", "END:VEVENT")
	if s.override {
		lines = append(lines, "BEGIN:VEVENT", "UID:m1@example.org", "RECURRENCE-ID:20261119T130000Z", "SEQUENCE:"+seq,
			"DTSTAMP:20261101T080000Z", "DTSTART:20261119T150000Z", "DTEND:20261119T160000Z", "SUMMARY:Review", "ORGANIZER:mailto:"+me)
		guests := s.overrideGuests
		if guests == nil {
			guests = s.guests
		}
		for _, g := range guests {
			lines = append(lines, "ATTENDEE:mailto:"+g)
		}
		lines = append(lines, "END:VEVENT")
	}
	return mustRead(t, ics(append(lines, "END:VCALENDAR")...))
}

func TestTheAppMailsTheGuestsOnlyWhereTheServerDoesNotSchedule(t *testing.T) {
	m := meeting(t, meetingShape{})
	if got := MailedAttendees(m, Own{me}, false); !slices.Equal(got, []string{"bo@example.org", "cy@example.org"}) {
		t.Errorf("got %v", got)
	}
	if got := MailedAttendees(m, Own{"ME@example.org"}, false); len(got) != 2 {
		t.Errorf("case: %v", got)
	}
	if got := MailedAttendees(m, Own{me}, true); len(got) != 0 {
		t.Errorf("server schedules: %v", got)
	}
}

func TestAGuestTheClientSchedulesIsMailedAndOneNobodySchedulesIsNot(t *testing.T) {
	if got := MailedAttendees(meeting(t, meetingShape{guestAgent: "CLIENT"}), Own{me}, true); len(got) != 2 {
		t.Errorf("client: %v", got)
	}
	if got := MailedAttendees(meeting(t, meetingShape{guestAgent: "NONE"}), Own{me}, false); len(got) != 0 {
		t.Errorf("none: %v", got)
	}
}

func TestNobodyIsMailedForAMeetingSomeoneElseOrganises(t *testing.T) {
	if got := MailedAttendees(meeting(t, meetingShape{}), Own{"bo@example.org"}, false); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestAGuestOnlyInAnOccurrenceIsMailedOnce(t *testing.T) {
	if got := MailedAttendees(meeting(t, meetingShape{override: true}), Own{me}, false); !slices.Equal(got, []string{"bo@example.org", "cy@example.org"}) {
		t.Errorf("got %v", got)
	}
}

func guestsOf(mails []ITIPMail) [][]string {
	var out [][]string
	for _, m := range mails {
		out = append(out, m.Guests)
	}
	return out
}

func TestTheRequestIsTheWholeMeetingWithoutWhatIsTheOwnersOwn(t *testing.T) {
	sent := Requests(meeting(t, meetingShape{override: true}), []string{"bo@example.org", "cy@example.org"}, organizerNow)
	if got := guestsOf(sent); len(got) != 1 || !slices.Equal(got[0], []string{"bo@example.org", "cy@example.org"}) {
		t.Fatalf("guests %v", got)
	}
	request := sent[0].Calendar
	if value(request, "METHOD") != "REQUEST" {
		t.Errorf("method %q", value(request, "METHOD"))
	}
	events := vevents(request)
	if len(events) != 2 {
		t.Fatalf("%d events", len(events))
	}
	for _, e := range events {
		if len(e.Components) != 0 || value(e, "DTSTAMP") != "20261106T212000Z" {
			t.Errorf("event %+v", e)
		}
		for _, p := range e.Properties {
			if strings.HasPrefix(p.Name, "X-") || slices.ContainsFunc(p.Params, func(q Parameter) bool {
				return strings.HasPrefix(q.Name, "SCHEDULE-") || strings.HasPrefix(q.Name, "X-")
			}) {
				t.Errorf("the owner's own %+v", p)
			}
		}
	}
	if value(events[0], "SEQUENCE") != "1" {
		t.Errorf("sequence %q", value(events[0], "SEQUENCE"))
	}
	read := mustITIP(t, Write(request), "")
	if read.Method != MethodRequest || !SenderMayApply(read, me) {
		t.Errorf("read %+v", read)
	}
}

func TestAGuestOfOneOccurrenceIsSentThatOccurrenceAlone(t *testing.T) {
	m := meeting(t, meetingShape{guests: []string{"bo@example.org"}, override: true, overrideGuests: []string{"bo@example.org", "dee@example.org"}})
	sent := Requests(m, []string{"bo@example.org", "dee@example.org"}, organizerNow)
	if got := guestsOf(sent); len(got) != 2 || !slices.Equal(got[0], []string{"bo@example.org"}) || !slices.Equal(got[1], []string{"dee@example.org"}) {
		t.Fatalf("guests %v", got)
	}
	dees := vevents(sent[1].Calendar)
	if len(dees) != 1 || value(dees[0], "RECURRENCE-ID") != "20261119T130000Z" {
		t.Errorf("dee's %+v", dees)
	}
	if n := len(vevents(sent[0].Calendar)); n != 2 {
		t.Errorf("bo's %d", n)
	}
}

func TestAGuestTakenOffOneOccurrenceGetsItsCancel(t *testing.T) {
	m := meeting(t, meetingShape{sequence: 2, override: true, overrideGuests: []string{"bo@example.org"}})
	cancels := OccurrenceCancels(m, []string{"bo@example.org", "cy@example.org"}, organizerNow)
	if got := guestsOf(cancels); len(got) != 1 || !slices.Equal(got[0], []string{"cy@example.org"}) {
		t.Fatalf("guests %v", got)
	}
	event := vevents(cancels[0].Calendar)[0]
	var attendees []string
	for _, a := range event.All("ATTENDEE") {
		attendees = append(attendees, a.Value)
	}
	if value(event, "RECURRENCE-ID") != "20261119T130000Z" || value(event, "STATUS") != "CANCELLED" || value(event, "SEQUENCE") != "2" ||
		!slices.Equal(attendees, []string{"mailto:cy@example.org"}) {
		t.Errorf("event %+v", event)
	}
	read := mustITIP(t, Write(cancels[0].Calendar), "")
	if read.Method != MethodCancel || read.RecurrenceID == nil || read.RecurrenceID.Value != "20261119T130000Z" {
		t.Errorf("read %+v", read)
	}
}

func TestNoOccurrenceCancelWhenEveryGuestIsOnEveryOccurrence(t *testing.T) {
	if got := OccurrenceCancels(meeting(t, meetingShape{override: true}), []string{"bo@example.org", "cy@example.org"}, organizerNow); len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

func TestNoRequestForAMeetingWithoutOrganiser(t *testing.T) {
	m := meeting(t, meetingShape{})
	for i := range m.Components {
		m.Components[i] = m.Components[i].Replacing("ORGANIZER")
	}
	if got := Requests(m, []string{"bo@example.org"}, organizerNow); len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

func TestTheCancelEndsTheWholeMeetingForTheGuestsNamed(t *testing.T) {
	cancel, ok := Cancel(meeting(t, meetingShape{sequence: 3, override: true}), []string{"cy@example.org"}, true, organizerNow)
	if !ok || value(cancel, "METHOD") != "CANCEL" || len(vevents(cancel)) != 1 {
		t.Fatalf("got %v %+v", ok, cancel)
	}
	event := vevents(cancel)[0]
	var attendees []string
	for _, a := range event.All("ATTENDEE") {
		attendees = append(attendees, a.Value)
	}
	if has(event, "RECURRENCE-ID") || value(event, "STATUS") != "CANCELLED" || value(event, "SEQUENCE") != "4" ||
		!slices.Equal(attendees, []string{"mailto:cy@example.org"}) {
		t.Errorf("event %+v", event)
	}
	for _, p := range event.Properties {
		if slices.ContainsFunc(p.Params, func(q Parameter) bool { return strings.HasPrefix(q.Name, "X-") }) {
			t.Errorf("an X- parameter on %s", p.Name)
		}
	}
	read := mustITIP(t, Write(cancel), "")
	if read.Method != MethodCancel || !SenderMayApply(read, me) {
		t.Errorf("read %+v", read)
	}
}

func TestACancelForGuestsTakenOffKeepsTheSequenceTheUpdateRaised(t *testing.T) {
	cancel, ok := Cancel(meeting(t, meetingShape{sequence: 3}), []string{"dee@example.org"}, false, organizerNow)
	if !ok || value(vevents(cancel)[0], "SEQUENCE") != "3" {
		t.Errorf("got %v %+v", ok, cancel)
	}
}

func TestNoCancelForNobody(t *testing.T) {
	if _, ok := Cancel(meeting(t, meetingShape{}), nil, true, organizerNow); ok {
		t.Error("a cancel for nobody")
	}
}
