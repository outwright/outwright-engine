// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

func icsText(lines []string) string { return strings.Join(lines, "\r\n") + "\r\n" }

func readCalendar(t *testing.T, lines []string) ical.Component {
	t.Helper()
	c, err := ical.Read([]byte(icsText(lines)))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return c
}

// roundTrip is the calendar written and read back, as the server would hand it over.
func roundTrip(t *testing.T, c ical.Component) ical.Component {
	t.Helper()
	back, err := ical.Read(ical.Write(c))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	return back
}

func wall(year, month, day, hour int, minute ...int) model.CivilTime {
	w := model.CivilTime{Year: year, Month: month, Day: day, Hour: hour}
	if len(minute) > 0 {
		w.Minute = minute[0]
	}
	return w
}

func stockholm(year, month, day, hour int, minute ...int) model.EventTime {
	return model.Zoned(wall(year, month, day, hour, minute...), "Europe/Stockholm")
}

func events(c ical.Component) []ical.Component {
	var out []ical.Component
	for _, e := range c.Components {
		if e.Name == "VEVENT" {
			out = append(out, e)
		}
	}
	return out
}

func firstSeries(t *testing.T, c ical.Component) model.EventSeries {
	t.Helper()
	found := Series(c)
	if len(found) == 0 {
		t.Fatal("no series")
	}
	return found[0]
}

func value(c ical.Component, name string) string {
	p, _ := c.First(name)
	return p.Value
}

func param(c ical.Component, name, parameter string) (string, bool) {
	p, ok := c.First(name)
	if !ok {
		return "", false
	}
	return p.LookupParam(parameter)
}

func update(details model.EventDetails, rule *model.RecurrenceRule, occurrence *model.EventTime) model.EventEdit {
	return model.EventEdit{Kind: model.EditUpdate, Details: &details, Rule: rule, Scope: model.EditScope{Occurrence: occurrence}}
}

func deleting(occurrence *model.EventTime) model.EventEdit {
	return model.EventEdit{Kind: model.EditDelete, Scope: model.EditScope{Occurrence: occurrence}}
}

func creating(details model.EventDetails, rule *model.RecurrenceRule) model.EventEdit {
	return model.EventEdit{Kind: model.EditCreate, Details: &details, Rule: rule}
}

func apply(t *testing.T, edit model.EventEdit, held *ical.Component, uid string) ical.Component {
	t.Helper()
	return roundTrip(t, Apply(edit, held, uid, []string{"jk@example.org"}))
}

var weekly = []string{
	"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
	"BEGIN:VEVENT", "UID:w@example.org", "DTSTAMP:20261101T080000Z",
	"DTSTART;TZID=Europe/Stockholm:20261109T090000", "DTEND;TZID=Europe/Stockholm:20261109T093000",
	"RRULE:FREQ=WEEKLY;COUNT=10", "SUMMARY:Standup", "SEQUENCE:2",
	"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:-PT10M", "END:VALARM",
	"END:VEVENT",
	"BEGIN:VEVENT", "UID:w@example.org", "RECURRENCE-ID;TZID=Europe/Stockholm:20261116T090000",
	"DTSTART;TZID=Europe/Stockholm:20261116T100000", "DTEND;TZID=Europe/Stockholm:20261116T103000",
	"SUMMARY:Standup (moved)", "END:VEVENT",
	"END:VCALENDAR",
}

var ranged = []string{
	"BEGIN:VCALENDAR",
	"BEGIN:VEVENT", "UID:r@example.org", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
	"DTEND;TZID=Europe/Stockholm:20261109T093000", "RRULE:FREQ=WEEKLY;COUNT=3", "SUMMARY:Sync", "END:VEVENT",
	"BEGIN:VEVENT", "UID:r@example.org", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Stockholm:20261116T090000",
	"DTSTART;TZID=Europe/Stockholm:20261116T100000", "DTEND;TZID=Europe/Stockholm:20261116T103000",
	"SUMMARY:Sync later", "END:VEVENT",
	"END:VCALENDAR",
}
var twoRanges = []string{
	"BEGIN:VCALENDAR",
	"BEGIN:VEVENT", "UID:r@example.org", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
	"DTEND;TZID=Europe/Stockholm:20261109T093000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Sync", "END:VEVENT",
	"BEGIN:VEVENT", "UID:r@example.org", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Stockholm:20261116T090000",
	"DTSTART;TZID=Europe/Stockholm:20261116T100000", "DTEND;TZID=Europe/Stockholm:20261116T103000",
	"SUMMARY:Sync later", "END:VEVENT",
	"BEGIN:VEVENT", "UID:r@example.org", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=Europe/Stockholm:20261123T090000",
	"DTSTART;TZID=Europe/Stockholm:20261123T110000", "DTEND;TZID=Europe/Stockholm:20261123T113000",
	"SUMMARY:Sync latest", "END:VEVENT",
	"END:VCALENDAR",
}

// onlineMeeting is a calendar of one event with the lines given, and an override with its own.
func conferenceCalendar(lines, override []string) []string {
	out := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
		"BEGIN:VEVENT", "UID:m@example.org", "DTSTAMP:20261101T080000Z",
		"DTSTART;TZID=Europe/Stockholm:20261109T090000", "DTEND;TZID=Europe/Stockholm:20261109T093000",
		"RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Review"}
	out = append(append(out, lines...), "END:VEVENT")
	if override != nil {
		out = append(out, "BEGIN:VEVENT", "UID:m@example.org", "RECURRENCE-ID;TZID=Europe/Stockholm:20261116T090000",
			"DTSTART;TZID=Europe/Stockholm:20261116T100000", "DTEND;TZID=Europe/Stockholm:20261116T103000", "SUMMARY:Review")
		out = append(append(out, override...), "END:VEVENT")
	}
	return append(out, "END:VCALENDAR")
}

var invitation = []string{
	"BEGIN:VCALENDAR",
	"BEGIN:VEVENT", "UID:i@example.org", "SEQUENCE:3", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
	"DTEND;TZID=Europe/Stockholm:20261109T093000", "RRULE:FREQ=WEEKLY;COUNT=3", "SUMMARY:Review",
	"ORGANIZER:mailto:boss@example.org",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:jk@example.org",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bo@example.org",
	"END:VEVENT",
	"BEGIN:VEVENT", "UID:i@example.org", "SEQUENCE:3", "RECURRENCE-ID;TZID=Europe/Stockholm:20261116T090000",
	"DTSTART;TZID=Europe/Stockholm:20261116T100000", "DTEND;TZID=Europe/Stockholm:20261116T103000",
	"SUMMARY:Review", "ORGANIZER:mailto:boss@example.org",
	"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:jk@example.org",
	"ATTENDEE;PARTSTAT=DECLINED:mailto:bo@example.org",
	"END:VEVENT",
	"END:VCALENDAR",
}

func ownResponses(t *testing.T, c ical.Component, email string) []model.Response {
	t.Helper()
	s := firstSeries(t, c)
	details := []model.EventDetails{*s.Base}
	for _, o := range s.Overrides {
		details = append(details, o.Details)
	}
	var out []model.Response
	for _, d := range details {
		a, _ := model.OwnAttendee(d, []string{email})
		out = append(out, a.Response)
	}
	return out
}
