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

func guestsOf(mails []ITIPMail) [][]string {
	var out [][]string
	for _, m := range mails {
		out = append(out, m.Guests)
	}
	return out
}

func attendeeValues(event Component) []string {
	var out []string
	for _, a := range event.All("ATTENDEE") {
		out = append(out, a.Value)
	}
	return out
}

// The meetings the owner organises: who the app mails, and the REQUEST and CANCEL it mails them.
func TestICalMeetingMail(t *testing.T) {
	both := []string{"bo@example.org", "cy@example.org"}

	step(t, "the app mails the guests only where the server does not schedule", func(t *testing.T) {
		m := meeting(t, meetingShape{})
		if got := MailedAttendees(m, Own{me}, false); !slices.Equal(got, both) {
			t.Errorf("got %v", got)
		}
		if got := MailedAttendees(m, Own{"ME@example.org"}, false); len(got) != 2 {
			t.Errorf("case: %v", got)
		}
		if got := MailedAttendees(m, Own{me}, true); len(got) != 0 {
			t.Errorf("server schedules: %v", got)
		}
		if got := MailedAttendees(meeting(t, meetingShape{guestAgent: "CLIENT"}), Own{me}, true); len(got) != 2 {
			t.Errorf("a guest the client schedules: %v", got)
		}
		if got := MailedAttendees(meeting(t, meetingShape{guestAgent: "NONE"}), Own{me}, false); len(got) != 0 {
			t.Errorf("a guest nobody schedules: %v", got)
		}
		if got := MailedAttendees(m, Own{"bo@example.org"}, false); len(got) != 0 {
			t.Errorf("a meeting someone else organises: %v", got)
		}
		if got := MailedAttendees(meeting(t, meetingShape{override: true}), Own{me}, false); !slices.Equal(got, both) {
			t.Errorf("a guest in an occurrence too is mailed once: %v", got)
		}
		extra := readICS(t, "BEGIN:VEVENT", "UID:u2", "DTSTAMP:20261123T100000Z", "DTSTART:20261201T100000Z",
			"ORGANIZER:mailto:info@example.org", "ATTENDEE:mailto:anna@example.org", "ATTENDEE:mailto:bo@example.org", "END:VEVENT")
		if got := MailedAttendees(extra, Own{"anna@example.org", "info@example.org"}, false); !slices.Equal(got, []string{"bo@example.org"}) {
			t.Errorf("a meeting from an extra address: %v", got)
		}
	})

	step(t, "the request is the whole meeting without what is the owner's own", func(t *testing.T) {
		sent := Requests(meeting(t, meetingShape{override: true}), both, organizerNow)
		if got := guestsOf(sent); len(got) != 1 || !slices.Equal(got[0], both) {
			t.Fatalf("guests %v", got)
		}
		request := sent[0].Calendar
		events := vevents(request)
		if value(request, "METHOD") != "REQUEST" || len(events) != 2 {
			t.Fatalf("method %q, %d events", value(request, "METHOD"), len(events))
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
		if read := mustITIP(t, Write(request), ""); value(events[0], "SEQUENCE") != "1" || read.Method != MethodRequest || !SenderMayApply(read, me) {
			t.Errorf("read %+v", read)
		}
		none := meeting(t, meetingShape{})
		for i := range none.Components {
			none.Components[i] = none.Components[i].Replacing("ORGANIZER")
		}
		if got := Requests(none, []string{"bo@example.org"}, organizerNow); len(got) != 0 {
			t.Errorf("a meeting without organiser: %+v", got)
		}
	})

	step(t, "a guest of one occurrence alone is sent that occurrence alone", func(t *testing.T) {
		m := meeting(t, meetingShape{guests: []string{"bo@example.org"}, override: true, overrideGuests: []string{"bo@example.org", "dee@example.org"}})
		sent := Requests(m, []string{"bo@example.org", "dee@example.org"}, organizerNow)
		if got := guestsOf(sent); len(got) != 2 || !slices.Equal(got[0], []string{"bo@example.org"}) || !slices.Equal(got[1], []string{"dee@example.org"}) {
			t.Fatalf("guests %v", got)
		}
		dees := vevents(sent[1].Calendar)
		if len(dees) != 1 || value(dees[0], "RECURRENCE-ID") != "20261119T130000Z" || len(vevents(sent[0].Calendar)) != 2 {
			t.Errorf("dee's %+v", dees)
		}
	})

	step(t, "a guest taken off one occurrence gets its cancel once, and stays off in later requests", func(t *testing.T) {
		now := meeting(t, meetingShape{sequence: 2, override: true, overrideGuests: []string{"bo@example.org"}})
		cancels := OccurrenceCancels(now, nil, both, organizerNow)
		if got := guestsOf(cancels); len(got) != 1 || !slices.Equal(got[0], []string{"cy@example.org"}) {
			t.Fatalf("guests %v", got)
		}
		event := vevents(cancels[0].Calendar)[0]
		if value(event, "RECURRENCE-ID") != "20261119T130000Z" || value(event, "STATUS") != "CANCELLED" || value(event, "SEQUENCE") != "2" ||
			!slices.Equal(attendeeValues(event), []string{"mailto:cy@example.org"}) {
			t.Errorf("event %+v", event)
		}
		if read := mustITIP(t, Write(cancels[0].Calendar), ""); read.Method != MethodCancel || read.RecurrenceID == nil || read.RecurrenceID.Value != "20261119T130000Z" {
			t.Errorf("read %+v", read)
		}
		if got := OccurrenceCancels(now, &now, both, organizerNow); len(got) != 0 {
			t.Errorf("told again: %v", guestsOf(got))
		}
		before := meeting(t, meetingShape{sequence: 1, guests: []string{"bo@example.org"}, override: true})
		if got := guestsOf(OccurrenceCancels(now, &before, both, organizerNow)); len(got) != 1 || !slices.Equal(got[0], []string{"cy@example.org"}) {
			t.Errorf("a guest new to the series is told the occurrence is off for them: %v", got)
		}
		if got := OccurrenceCancels(meeting(t, meetingShape{override: true}), nil, both, organizerNow); len(got) != 0 {
			t.Errorf("every guest on every occurrence: %+v", got)
		}
		later := meeting(t, meetingShape{sequence: 3, override: true, overrideGuests: []string{"bo@example.org"}})
		later.Components[0] = later.Components[0].Replacing("SUMMARY", NewProperty("SUMMARY", "Review, renamed"))
		if got := OccurrenceCancels(later, &now, both, organizerNow); len(got) != 0 {
			t.Errorf("cancelled again: %v", guestsOf(got))
		}
		var bo, cy []Component
		for _, m := range Requests(later, both, organizerNow) {
			if slices.Contains(m.Guests, "bo@example.org") {
				bo = vevents(m.Calendar)
			}
			if slices.Contains(m.Guests, "cy@example.org") {
				cy = vevents(m.Calendar)
			}
		}
		exdates := func(events []Component) []string {
			var out []string
			for _, e := range events {
				if !hasProp(e, "RECURRENCE-ID") {
					for _, x := range e.All("EXDATE") {
						out = append(out, x.Value)
					}
				}
			}
			return out
		}
		if got := exdates(cy); len(cy) != 1 || !slices.Equal(got, []string{"20261119T130000Z"}) {
			t.Errorf("cy's %d events, exdates %v", len(cy), got)
		}
		if got := exdates(bo); len(bo) != 2 || len(got) != 0 {
			t.Errorf("bo's %d events, exdates %v", len(bo), got)
		}
		if series, _ := seriesEvent(later); hasProp(series, "EXDATE") {
			t.Errorf("the owner's copy changed: %+v", series)
		}
	})

	step(t, "the cancel ends the whole meeting for the guests named", func(t *testing.T) {
		cancel, ok := Cancel(meeting(t, meetingShape{sequence: 3, override: true}), []string{"cy@example.org"}, true, organizerNow)
		if !ok || value(cancel, "METHOD") != "CANCEL" || len(vevents(cancel)) != 1 {
			t.Fatalf("got %v %+v", ok, cancel)
		}
		event := vevents(cancel)[0]
		if has(event, "RECURRENCE-ID") || value(event, "STATUS") != "CANCELLED" || value(event, "SEQUENCE") != "4" ||
			!slices.Equal(attendeeValues(event), []string{"mailto:cy@example.org"}) {
			t.Errorf("event %+v", event)
		}
		for _, p := range event.Properties {
			if slices.ContainsFunc(p.Params, func(q Parameter) bool { return strings.HasPrefix(q.Name, "X-") }) {
				t.Errorf("an X- parameter on %s", p.Name)
			}
		}
		if read := mustITIP(t, Write(cancel), ""); read.Method != MethodCancel || !SenderMayApply(read, me) {
			t.Errorf("read %+v", read)
		}
		taken, ok := Cancel(meeting(t, meetingShape{sequence: 3}), []string{"dee@example.org"}, false, organizerNow)
		if !ok || value(vevents(taken)[0], "SEQUENCE") != "3" {
			t.Errorf("a cancel for a guest taken off keeps the sequence the update raised: %v %+v", ok, taken)
		}
		if _, ok := Cancel(meeting(t, meetingShape{}), nil, true, organizerNow); ok {
			t.Error("a cancel for nobody")
		}
	})
}
