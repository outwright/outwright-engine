// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// The answers, own reminders and merge, which Swift tests only through its syncs (Tasks 4 and 5
// port those); here each on its own.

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
	var out []model.Response
	for _, d := range append([]model.EventDetails{*s.Base}, overrideDetails(s)...) {
		a, _ := model.OwnAttendee(d, []string{email})
		out = append(out, a.Response)
	}
	return out
}

func overrideDetails(s model.EventSeries) []model.EventDetails {
	var out []model.EventDetails
	for _, o := range s.Overrides {
		out = append(out, o.Details)
	}
	return out
}

func TestAnAnswerToTheEventIsOnEveryVEVENTAndKeepsTheSequence(t *testing.T) {
	held := readCalendar(t, invitation)
	answered := apply(t, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseAccepted}, &held, "i@example.org")
	got := ownResponses(t, answered, "jk@example.org")
	if len(got) != 2 || got[0] != model.ResponseAccepted || got[1] != model.ResponseAccepted {
		t.Errorf("answers: %v", got)
	}
	for _, e := range events(answered) {
		if value(e, "SEQUENCE") != "3" {
			t.Errorf("sequence: %q", value(e, "SEQUENCE"))
		}
	}
}

func TestAnAnswerToOneOccurrenceIsOnItsOverrideOnly(t *testing.T) {
	held := readCalendar(t, invitation)
	at := stockholm(2026, 11, 16, 9)
	answered := apply(t, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseDeclined, Scope: model.EditScope{Occurrence: &at}}, &held, "i@example.org")
	got := ownResponses(t, answered, "jk@example.org")
	if len(got) != 2 || got[0] != model.ResponseNeedsAction || got[1] != model.ResponseDeclined {
		t.Errorf("answers: %v", got)
	}
}

func TestAGuestsAnswerLeavesAnOccurrenceTheyAnsweredThemselves(t *testing.T) {
	held := readCalendar(t, invitation)
	answered := apply(t, model.EventEdit{Kind: model.EditGuestAnswer, Email: "BO@example.org", Response: model.ResponseAccepted}, &held, "i@example.org")
	got := ownResponses(t, answered, "bo@example.org")
	if len(got) != 2 || got[0] != model.ResponseAccepted || got[1] != model.ResponseDeclined {
		t.Errorf("answers: %v", got)
	}
}

func TestAnOwnReminderOnAnOccurrenceMakesItsOverrideFromTheSeries(t *testing.T) {
	held := readCalendar(t, invitation)
	at := stockholm(2026, 11, 23, 9)
	five := 5
	reminded := apply(t, model.EventEdit{Kind: model.EditOwnReminder, Reminder: &five, Scope: model.EditScope{Occurrence: &at}}, &held, "i@example.org")
	s := firstSeries(t, reminded)
	if s.Base.Reminder != nil {
		t.Errorf("the series got a reminder: %v", *s.Base.Reminder)
	}
	var made *model.EventOverride
	for i := range s.Overrides {
		if s.Overrides[i].RecurrenceID == at {
			made = &s.Overrides[i]
		}
	}
	if made == nil || made.Details.Reminder == nil || *made.Details.Reminder != 5 || made.Details.Start != at || made.Details.Sequence != 3 {
		t.Fatalf("override: %+v", made)
	}
	// On the whole event, the series event's alarm is set.
	all := apply(t, model.EventEdit{Kind: model.EditOwnReminder, Reminder: &five}, &held, "i@example.org")
	if r := firstSeries(t, all).Base.Reminder; r == nil || *r != 5 {
		t.Errorf("series reminder: %v", r)
	}
}

func TestApplyLeavesTheHeldObjectAsItWas(t *testing.T) {
	held := readCalendar(t, weekly)
	before := ical.Write(held)
	at := stockholm(2026, 11, 16, 9)
	details := *firstSeries(t, held).Base
	details.Title = "Changed"
	for _, edit := range []model.EventEdit{update(details, nil, nil), update(details, nil, &at), deleting(&at), deleting(nil)} {
		Apply(edit, &held, "w@example.org", []string{"jk@example.org"})
		if string(ical.Write(held)) != string(before) {
			t.Fatalf("%s changed the held object", edit.Kind)
		}
	}
}

func TestMergedTakesTheOwnersChangesOverTheServers(t *testing.T) {
	base := model.EventDetails{Title: "Plan", Place: "Room 1", Start: stockholm(2026, 11, 9, 9), End: stockholm(2026, 11, 9, 10)}
	ours := base
	ours.Title = "Plan, again"
	ours.Start, ours.End = stockholm(2026, 11, 9, 11), stockholm(2026, 11, 9, 12)
	theirs := base
	theirs.Place = "Room 2"
	theirs.Title = "Their plan"
	got := Merged(base, ours, theirs)
	if got.Title != "Plan, again" || got.Place != "Room 2" || got.Start != ours.Start || got.End != ours.End {
		t.Errorf("merged: %+v", got)
	}
}

func TestEventFromReadsTheFirstSeries(t *testing.T) {
	s, err := EventFrom([]byte(icsText(weekly)))
	if err != nil || s.UID != "w@example.org" {
		t.Errorf("%+v %v", s, err)
	}
	if _, err := EventFrom([]byte(icsText([]string{"BEGIN:VCALENDAR", "BEGIN:VTODO", "UID:t", "END:VTODO", "END:VCALENDAR"}))); !errors.Is(err, ErrNoEvent) {
		t.Errorf("no event: %v", err)
	}
	if _, err := EventFrom([]byte("not a calendar")); err == nil {
		t.Error("junk read")
	}
}
