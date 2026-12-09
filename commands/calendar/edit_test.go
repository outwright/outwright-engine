// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The editor's opening form and its save (EventEditorModelTests): what is opened of an occurrence
// or the whole series, and how a save of the series moves it.

const sthlm = "Europe/Stockholm"

// object is a calendar object of the VEVENTs given (each its lines), with zones' VTIMEZONEs first.
func object(zones []string, events ...[]string) string {
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN"}
	lines = append(lines, zones...)
	for _, e := range events {
		lines = append(append(append(lines, "BEGIN:VEVENT", "DTSTAMP:20261101T080000Z"), e...), "END:VEVENT")
	}
	return strings.Join(append(lines, "END:VCALENDAR"), "\r\n") + "\r\n"
}

// at is a time in Stockholm on a day of November 2026, as an iCalendar property's value.
func at(name string, day, hour, minute int) string {
	return name + ";TZID=" + sthlm + ":" + time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC).Format("20060102T150405")
}

// standup is a daily stand-up at 9 in Stockholm from November 20, the 21st's occurrence moved to
// 9:30 and named "Moved stand-up".
func standup() string {
	return object(nil,
		[]string{"UID:standup", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Stand-up", "RRULE:FREQ=DAILY"},
		[]string{"UID:standup", at("RECURRENCE-ID", 21, 9, 0), at("DTSTART", 21, 9, 30), at("DTEND", 21, 10, 0), "SUMMARY:Moved stand-up"})
}

// ranged is the daily stand-up moved to 9:30, half an hour, and renamed title from the 21st on
// (RANGE=THISANDFUTURE), with more VEVENTs after.
func ranged(title string, more ...[]string) string {
	return object(nil, append([][]string{
		{"UID:ranged", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Stand-up", "RRULE:FREQ=DAILY"},
		{"UID:ranged", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=" + sthlm + ":20261121T090000", at("DTSTART", 21, 9, 30),
			at("DTEND", 21, 10, 0), "SUMMARY:" + title},
	}, more...)...)
}

// on is the event's occurrence on a day of November 2026.
func (f *fixture) on(id string, day int) calendarcmd.Event {
	f.t.Helper()
	d := time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	for _, e := range f.events(map[string]string{"from": d, "to": d}) {
		if e.ID == id {
			return e
		}
	}
	f.t.Fatalf("no occurrence of %s on the %d", id, day)
	return calendarcmd.Event{}
}

// days is the event's occurrences from the first day to the last, in order.
func (f *fixture) days(id string, first, last int) []calendarcmd.Event {
	f.t.Helper()
	var out []calendarcmd.Event
	for _, e := range f.events(map[string]string{"from": time.Date(2026, 11, first, 0, 0, 0, 0, time.UTC).Format(time.DateOnly),
		"to": time.Date(2026, 11, last, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)}) {
		if e.ID == id {
			out = append(out, e)
		}
	}
	return out
}

func starts(events []calendarcmd.Event) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Start)
	}
	return out
}

// stockholmAt is an instant in Stockholm on a day of November 2026, as a list gives it.
func stockholmAt(day, hour, minute int) string {
	return time.Date(2026, 11, day, hour, minute, 0, 0, stockholm).UTC().Format(time.RFC3339)
}

// seriesID is the one event of the week titled so.
func (f *fixture) seriesID(title string) string {
	f.t.Helper()
	for _, e := range f.events(map[string]string{"from": "2026-11-19", "to": "2026-11-25"}) {
		if e.Title == title {
			return e.ID
		}
	}
	f.t.Fatalf("no event %q", title)
	return ""
}

// edit is calendar.edit's form for the occurrence in scope.
func (f *fixture) edit(e calendarcmd.Event, scope string) calendarcmd.Edit {
	f.t.Helper()
	a, _ := answer[calendarcmd.EditAnswer](f, "calendar.edit", map[string]string{"id": e.ID, "occurrence": e.Occurrence, "scope": scope}, "")
	return a.Edit
}

// form is a save's params as the editor sends them from what it opened.
func form(e calendarcmd.Edit) map[string]string {
	p := map[string]string{"title": e.Title, "place": e.Place, "notes": e.Notes, "start": e.Start, "end": e.End, "show_as": e.ShowAs,
		"rule": e.Rule}
	if e.Private {
		p["private"] = protocol.BoolYes
	}
	var guests []string
	for _, a := range e.Attendees {
		guests = append(guests, a.Email)
	}
	p["guests"] = strings.Join(guests, ", ")
	for k, v := range p {
		if v == "" {
			delete(p, k)
		}
	}
	return p
}

// save runs calendar.save of the occurrence in scope with the form, changed by more.
func (f *fixture) save(e calendarcmd.Event, scope string, fields map[string]string, more map[string]string) string {
	f.t.Helper()
	p := maps.Clone(fields)
	maps.Copy(p, more)
	p["id"], p["scope"] = e.ID, scope
	if e.Occurrence != "" {
		p["occurrence"] = e.Occurrence
	}
	a, _ := answer[calendarcmd.IDAnswer](f, "calendar.save", p, "")
	return a.ID
}

func (f *fixture) series(id string) model.EventSeries {
	f.t.Helper()
	eid, err := model.ParseEventID(id)
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := f.env.DAV.Series(ctx, eid)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func wall(day, hour, minute int) model.CivilTime {
	return model.CivilTime{Year: 2026, Month: 11, Day: day, Hour: hour, Minute: minute}
}

// editSeriesTitleKeepsOverrides: the series opened at an occurrence shows the series' fields at
// that occurrence's times, and a change of its title alone keeps the changed occurrences.
func TestEditingTheSeriesTitleKeepsItsChangedOccurrences(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(standup(), "standup", f.work)
	f.connect()
	opened := f.on(f.seriesID("Stand-up"), 22)
	e := f.edit(opened, "event")
	if e.Title != "Stand-up" || e.Start != "2026-11-22T09:00:00[Europe/Stockholm]" || e.End != "2026-11-22T10:00:00[Europe/Stockholm]" ||
		!e.Series || e.Rule != "FREQ=DAILY" || !e.Exceptions || e.Calendar != opened.Calendar {
		t.Fatalf("opened %+v", e)
	}
	f.save(opened, "event", form(e), map[string]string{"title": "Daily stand-up"})
	s := f.series(opened.ID)
	if s.Base.Title != "Daily stand-up" || s.Base.Start != model.Zoned(wall(20, 9, 0), sthlm) {
		t.Errorf("base %+v", s.Base)
	}
	if len(s.Overrides) != 1 || s.Overrides[0].Details.Title != "Moved stand-up" {
		t.Errorf("overrides %+v", s.Overrides)
	}
}

// editSeriesTimeWarnsAndDropsOverrides: moving the series' times drops its changed occurrences,
// and it moves by as much from its own first day.
func TestMovingTheSeriesMovesItFromItsFirstDayAndDropsItsChanges(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(standup(), "standup", f.work)
	f.connect()
	opened := f.on(f.seriesID("Stand-up"), 22)
	f.save(opened, "event", form(f.edit(opened, "event")), map[string]string{"start": "2026-11-22T10:00:00[Europe/Stockholm]",
		"end": "2026-11-22T11:00:00[Europe/Stockholm]"})
	s := f.series(opened.ID)
	if len(s.Overrides) != 0 {
		t.Errorf("overrides %+v", s.Overrides)
	}
	if s.Base.Start != model.Zoned(wall(20, 10, 0), sthlm) || s.Base.End != model.Zoned(wall(20, 11, 0), sthlm) {
		t.Errorf("base %+v – %+v", s.Base.Start, s.Base.End)
	}
}

// anOccurrenceInAZoneOnlyItsObjectDefinesKeepsItsEnd.
func TestAnOccurrenceInAZoneOnlyItsObjectDefinesKeepsItsEnd(t *testing.T) {
	f := newFixture(t)
	zone := "Example Standard Time"
	f.caldav.PutEvent(object([]string{"BEGIN:VTIMEZONE", "TZID:" + zone, "BEGIN:STANDARD", "DTSTART:19700101T000000",
		"TZOFFSETFROM:+0500", "TZOFFSETTO:+0500", "END:STANDARD", "END:VTIMEZONE"},
		[]string{"UID:far", "DTSTART;TZID=" + zone + ":20261120T090000", "DTEND;TZID=" + zone + ":20261120T100000",
			"SUMMARY:Far stand-up", "RRULE:FREQ=DAILY"}), "far", f.work)
	f.connect()
	e := f.edit(f.on(f.seriesID("Far stand-up"), 22), "occurrence")
	// Opened in the IANA zone that keeps the object's +05:00.
	loc, err := time.LoadLocation(e.Zone)
	if err != nil || e.Start != "2026-11-22T09:00:00["+e.Zone+"]" || e.End != "2026-11-22T10:00:00["+e.Zone+"]" {
		t.Fatalf("opened %s – %s", e.Start, e.End)
	}
	if _, off := time.Date(2026, 11, 22, 9, 0, 0, 0, loc).Zone(); off != 5*3600 {
		t.Errorf("%s is not +05:00", e.Zone)
	}
	if e.Exceptions {
		t.Error("one occurrence's edit drops nothing")
	}
}

// editThisOccurrenceOnly.
func TestEditingOneOccurrenceChangesItAlone(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(standup(), "standup", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 22)
	e := f.edit(opened, "occurrence")
	if e.Start != "2026-11-22T09:00:00[Europe/Stockholm]" {
		t.Fatalf("opened %+v", e)
	}
	f.save(opened, "occurrence", form(e), map[string]string{"title": "Long stand-up", "end": "2026-11-22T11:00:00[Europe/Stockholm]"})
	s := f.series(id)
	if s.Base.Title != "Stand-up" || len(s.Overrides) != 2 {
		t.Errorf("series %+v", s)
	}
	if got := f.on(id, 22); got.Title != "Long stand-up" || got.End != stockholmAt(22, 11, 0) {
		t.Errorf("the 22nd %+v", got)
	}
	if got := f.on(id, 23); got.Title != "Stand-up" {
		t.Errorf("the 23rd %+v", got)
	}
}

// editTheRangeOwnOccurrenceStopsAtTheNextRange.
func TestEditingARangesOwnOccurrenceStopsAtTheNextRange(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Later stand-up", []string{"UID:ranged", "RECURRENCE-ID;RANGE=THISANDFUTURE;TZID=" + sthlm + ":20261122T090000",
		at("DTSTART", 22, 11, 0), at("DTEND", 22, 12, 0), "SUMMARY:Latest stand-up"}), "ranged", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 21)
	f.save(opened, "occurrence", form(f.edit(opened, "occurrence")), map[string]string{"title": "Renamed stand-up"})
	s := f.series(id)
	ranges := map[model.EventTime]bool{}
	for _, o := range s.Overrides {
		ranges[o.RecurrenceID] = o.ThisAndFuture
	}
	if len(s.Overrides) != 2 || ranges[model.Zoned(wall(21, 9, 0), sthlm)] || !ranges[model.Zoned(wall(22, 9, 0), sthlm)] {
		t.Errorf("overrides %+v", s.Overrides)
	}
	days := f.days(id, 21, 23)
	if got := titles(days); !slices.Equal(got, []string{"Renamed stand-up", "Latest stand-up", "Latest stand-up"}) {
		t.Errorf("titles %q", got)
	}
	if got := starts(days); !slices.Equal(got, []string{stockholmAt(21, 9, 30), stockholmAt(22, 11, 0), stockholmAt(23, 11, 0)}) {
		t.Errorf("starts %q", got)
	}
}

// aSeriesEditReachesARangeWhereItKeptTheSeriesFields.
func TestASeriesEditReachesARangeThatKeptTheSeriesFields(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Stand-up"), "ranged", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 20)
	f.save(opened, "event", form(f.edit(opened, "event")), map[string]string{"title": "Daily", "place": "Room 1"})
	days := f.days(id, 20, 22)
	if got := titles(days); !slices.Equal(got, []string{"Daily", "Daily", "Daily"}) {
		t.Errorf("titles %q", got)
	}
	for _, d := range days {
		if d.Place != "Room 1" {
			t.Errorf("place %q", d.Place)
		}
	}
	if got := starts(days); !slices.Equal(got, []string{stockholmAt(20, 9, 0), stockholmAt(21, 9, 30), stockholmAt(22, 9, 30)}) {
		t.Errorf("starts %q", got)
	}
}

// aSeriesEditLeavesWhatARangeChangedOnPurpose.
func TestASeriesEditLeavesWhatARangeChangedOnPurpose(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Later stand-up"), "ranged", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 20)
	f.save(opened, "event", form(f.edit(opened, "event")), map[string]string{"title": "Daily", "place": "Room 1"})
	days := f.days(id, 20, 22)
	if got := titles(days); !slices.Equal(got, []string{"Daily", "Later stand-up", "Later stand-up"}) {
		t.Errorf("titles %q", got)
	}
	for _, d := range days {
		if d.Place != "Room 1" {
			t.Errorf("place %q", d.Place)
		}
	}
}

// editThisOccurrenceInsideARangeStartsFromTheRange: an occurrence in a range opens with the
// range's fields and times.
func TestEditingAnOccurrenceInsideARangeStartsFromTheRange(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Later stand-up"), "ranged", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 23)
	e := f.edit(opened, "occurrence")
	if e.Title != "Later stand-up" || e.Start != "2026-11-23T09:30:00[Europe/Stockholm]" || e.End != "2026-11-23T10:00:00[Europe/Stockholm]" {
		t.Fatalf("opened %+v", e)
	}
	series := f.edit(opened, "event")
	if series.Title != "Stand-up" || series.Start != e.Start || series.End != e.End {
		t.Errorf("the series opened in the range %+v", series)
	}
	f.save(opened, "occurrence", form(e), map[string]string{"title": "Single stand-up"})
	var ranges []bool
	for _, o := range f.series(id).Overrides {
		ranges = append(ranges, o.ThisAndFuture)
	}
	if !slices.Equal(ranges, []bool{true, false}) {
		t.Errorf("ranges %v", ranges)
	}
	if got := f.on(id, 23); got.Title != "Single stand-up" || got.Start != stockholmAt(23, 9, 30) {
		t.Errorf("the 23rd %+v", got)
	}
	if got := f.on(id, 24); got.Title != "Later stand-up" {
		t.Errorf("the 24th %+v", got)
	}
}

// editTheRangeOwnOccurrenceChangesItAlone.
func TestEditingARangesOwnOccurrenceChangesItAlone(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Later stand-up"), "ranged", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	opened := f.on(id, 21)
	f.save(opened, "occurrence", form(f.edit(opened, "occurrence")), map[string]string{"title": "Renamed stand-up"})
	s := f.series(id)
	var ids []model.EventTime
	var ranges []bool
	for _, o := range s.Overrides {
		ids, ranges = append(ids, o.RecurrenceID), append(ranges, o.ThisAndFuture)
	}
	if !slices.Equal(ids, []model.EventTime{model.Zoned(wall(21, 9, 0), sthlm), model.Zoned(wall(22, 9, 0), sthlm)}) || !slices.Equal(ranges, []bool{false, true}) {
		t.Fatalf("overrides %+v", s.Overrides)
	}
	if last := s.Overrides[1].Details; last.Start != model.Zoned(wall(22, 9, 30), sthlm) || last.End != model.Zoned(wall(22, 10, 0), sthlm) {
		t.Errorf("the range from the 22nd %+v – %+v", last.Start, last.End)
	}
	days := f.days(id, 21, 23)
	if got := titles(days); !slices.Equal(got, []string{"Renamed stand-up", "Later stand-up", "Later stand-up"}) {
		t.Errorf("titles %q", got)
	}
	if got := starts(days); !slices.Equal(got, []string{stockholmAt(21, 9, 30), stockholmAt(22, 9, 30), stockholmAt(23, 9, 30)}) {
		t.Errorf("starts %q", got)
	}
}

// aSeriesMovedAcrossTheSummerTimeChangeKeepsItsClock.
func TestASeriesMovedAcrossTheSummerTimeChangeKeepsItsClock(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil, []string{"UID:s", "DTSTART;TZID=" + sthlm + ":20261020T090000", "DTEND;TZID=" + sthlm + ":20261020T100000",
		"SUMMARY:Series", "RRULE:FREQ=DAILY"}), "s", f.work)
	f.connect()
	opened := f.on(f.seriesID("Series"), 22)
	f.save(opened, "event", form(f.edit(opened, "event")), map[string]string{"start": "2026-11-22T10:00:00[Europe/Stockholm]",
		"end": "2026-11-22T11:00:00[Europe/Stockholm]"})
	want := model.Zoned(model.CivilTime{Year: 2026, Month: 10, Day: 20, Hour: 10}, sthlm)
	if got := f.series(opened.ID).Base.Start; got != want {
		t.Errorf("start %+v", got)
	}
}

// aUTCOccurrenceMovedInAPickedZoneMovesTheSeriesByItsClock.
func TestAUTCOccurrenceMovedInAPickedZoneMovesTheSeriesByItsClock(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil,
		[]string{"UID:s", "DTSTART;TZID=" + sthlm + ":20261020T090000", "DTEND;TZID=" + sthlm + ":20261020T100000", "SUMMARY:Series", "RRULE:FREQ=DAILY"},
		[]string{"UID:s", at("RECURRENCE-ID", 22, 9, 0), "DTSTART:20261122T083000Z", "DTEND:20261122T093000Z", "SUMMARY:Series"}), "s", f.work)
	f.connect()
	opened := f.on(f.seriesID("Series"), 22)
	e := f.edit(opened, "event")
	if e.Start != "2026-11-22T08:30:00Z" || e.End != "2026-11-22T09:30:00Z" {
		t.Fatalf("opened %s – %s", e.Start, e.End)
	}
	f.save(opened, "event", form(e), map[string]string{"start": "2026-11-22T10:30:00[Europe/Berlin]", "end": "2026-11-22T11:30:00[Europe/Berlin]"})
	want := model.Zoned(model.CivilTime{Year: 2026, Month: 10, Day: 20, Hour: 10}, "Europe/Berlin")
	if got := f.series(opened.ID).Base.Start; got != want {
		t.Errorf("start %+v", got)
	}
}

// peopleBecomeAttendees: the guests are the event's attendees and the calendar's account its
// organiser; one already invited keeps their answer; reopened, the guests are there again.
func TestGuestsBecomeAttendees(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	saved, _ := answer[calendarcmd.IDAnswer](f, "calendar.save", map[string]string{"calendar": f.calendarNamed("Work").ID, "title": "Planning",
		"start": "2026-11-20T09:00:00[Europe/Stockholm]", "end": "2026-11-20T10:00:00[Europe/Stockholm]", "guests": "Maja Ek <maja.ek@example.org>"}, "")
	base := f.series(saved.ID).Base
	if len(base.Attendees) != 1 || base.Attendees[0].Email != "maja.ek@example.org" || base.Attendees[0].Name != "Maja Ek" ||
		base.Organizer != imapserver.User {
		t.Fatalf("saved %+v", base)
	}
	opened := f.only("Planning")
	if !opened.Editable {
		t.Error("the owner's meeting is editable")
	}
	e := f.edit(opened, "event")
	if len(e.Attendees) != 1 || e.Attendees[0].Email != "maja.ek@example.org" || e.Organizer == nil || e.Organizer.Email != imapserver.User {
		t.Errorf("reopened %+v", e)
	}
	f.env.SendChanges(t)
	if got := f.mailed()["maja.ek@example.org"]; !slices.Equal(got, []string{"REQUEST"}) {
		t.Errorf("maja was mailed %q", got)
	}
}

// One already invited keeps their answer when the guests change.
func TestAGuestKeptKeepsTheirAnswer(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("m", "Board", 30, "ORGANIZER:mailto:"+imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+imapserver.User,
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:bo@example.org"), "m", f.work)
	f.connect()
	opened := f.only("Board")
	e := f.edit(opened, "event")
	f.save(opened, "event", form(e), map[string]string{"guests": "bo@example.org, ny@example.org"})
	answers := map[string]model.Response{}
	for _, a := range f.series(opened.ID).Base.Attendees {
		answers[a.Email] = a.Response
	}
	if len(answers) != 3 || answers["bo@example.org"] != model.ResponseAccepted || answers["ny@example.org"] != model.ResponseNeedsAction {
		t.Errorf("attendees %v", answers)
	}
}

// showAsAndPrivateAreSaved; days make an all-day event, its end the last day.
func TestShowAsPrivateAndDaysAreSaved(t *testing.T) {
	f := newFixture(t)
	f.connect()
	saved, _ := answer[calendarcmd.IDAnswer](f, "calendar.save", map[string]string{"title": "Dentist", "show_as": "away", "private": "yes",
		"start": "2026-11-20", "end": "2026-11-21", "reminder": "60"}, "")
	base := f.series(saved.ID).Base
	if base.ShowAs != model.ShowAsAway || !base.IsPrivate || base.Start != model.DateOnly(2026, 11, 20) || base.End != model.DateOnly(2026, 11, 22) ||
		base.Reminder == nil || *base.Reminder != 60 {
		t.Errorf("saved %+v", base)
	}
	e := f.edit(f.only("Dentist"), "event")
	if e.Start != "2026-11-20" || e.End != "2026-11-21" || e.ShowAs != "away" || !e.Private || e.Reminder == nil || *e.Reminder != 60 || e.Series {
		t.Errorf("opened %+v", e)
	}
}

// aCustomRuleGraphCantHoldBlocksSaving.
func TestARuleGraphCantHoldIsNotSaved(t *testing.T) {
	f := newFixture(t)
	f.connect()
	f.overGraph()
	params := map[string]string{"title": "Series", "start": "2026-11-20T09:00:00[Europe/Stockholm]", "end": "2026-11-20T10:00:00[Europe/Stockholm]",
		"rule": "FREQ=HOURLY;INTERVAL=4;COUNT=3"}
	if _, err := f.run("calendar.save", params); code(err) != calendarcmd.CodeRuleUnsupported {
		t.Errorf("hourly over Graph: %v", err)
	}
	params["rule"] = "FREQ=WEEKLY;BYDAY=FR"
	if _, err := f.run("calendar.save", params); err != nil {
		t.Errorf("weekly over Graph: %v", err)
	}
}

// What the owner can't change this way, and what is no form, is refused.
func TestASaveRefusesWhatIsNotTheOwnersOrNoForm(t *testing.T) {
	f := newFixture(t)
	f.caldav.AddCalendar("Holidays", davserver.Calendar{ReadOnly: true})
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.caldav.PutEvent(event("other", "Theirs", 30, "ORGANIZER:mailto:someone@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:someone@example.org"), "other", f.work)
	f.connect()
	times := map[string]string{"start": "2026-11-20T09:00:00Z", "end": "2026-11-20T10:00:00Z"}
	with := func(more map[string]string) map[string]string {
		p := maps.Clone(times)
		maps.Copy(p, more)
		return p
	}
	for name, c := range map[string]struct {
		params map[string]string
		code   string
	}{
		"an invitation":        {with(map[string]string{"id": f.only("Planning").ID}), calendarcmd.CodeNotEditable},
		"someone's meeting":    {with(map[string]string{"id": f.only("Theirs").ID}), calendarcmd.CodeNotEditable},
		"a read-only one":      {with(map[string]string{"calendar": f.calendarNamed("Holidays").ID}), calendarcmd.CodeNotEditable},
		"an end before":        {with(map[string]string{"end": "2026-11-20T08:00:00Z"}), protocol.CodeResolveFailed},
		"a day and a time":     {with(map[string]string{"end": "2026-11-20"}), protocol.CodeResolveFailed},
		"no time":              {with(map[string]string{"start": "Friday at nine"}), protocol.CodeResolveFailed},
		"an unknown zone":      {with(map[string]string{"start": "2026-11-20T09:00:00[Nowhere/Land]"}), protocol.CodeResolveFailed},
		"a rule that is none":  {with(map[string]string{"rule": "FREQ=SOMETIMES"}), protocol.CodeResolveFailed},
		"a guest that is none": {with(map[string]string{"guests": "not an address"}), protocol.CodeResolveFailed},
	} {
		if _, err := f.run("calendar.save", c.params); code(err) != c.code {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Under the drafts rule a meeting is not saved, since its guests would be told; an event without
// guests is.
func TestUnderTheDraftsRuleOnlyAnEventWithoutGuestsIsSaved(t *testing.T) {
	f := newFixture(t)
	f.connect()
	params := map[string]string{"title": "Alone", "start": "2026-11-20T09:00:00Z", "end": "2026-11-20T10:00:00Z"}
	if _, err := f.runAs(true, "calendar.save", params, ""); err != nil {
		t.Errorf("without guests: %v", err)
	}
	params["guests"] = "bo@example.org"
	if _, err := f.runAs(true, "calendar.save", params, ""); code(err) != protocol.CodeRefused {
		t.Errorf("with guests: %v", err)
	}
}

// An occurrence a range moved off its own time is read by the occurrence a list gave.
func TestAnOccurrenceARangeMovedIsReadByItsOccurrence(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(ranged("Later stand-up"), "ranged", f.work)
	f.connect()
	listed := f.on(f.seriesID("Stand-up"), 23)
	got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": listed.ID, "occurrence": listed.Occurrence}, "")
	if got.Event.Start != listed.Start || got.Event.Title != "Later stand-up" {
		t.Errorf("read %+v, listed %+v", got.Event, listed)
	}
}

// bigMeeting is a meeting of the owner's with n guests, g0@example.org on.
func bigMeeting(f *fixture, n int) calendarcmd.Event {
	f.t.Helper()
	lines := []string{"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User}
	for i := range n {
		lines = append(lines, fmt.Sprintf("ATTENDEE;PARTSTAT=ACCEPTED:mailto:g%d@example.org", i))
	}
	f.caldav.PutEvent(event("big", "All hands", 30, lines...), "big", f.work)
	f.connect()
	return f.only("All hands")
}

// guestsOfSeries is the series' guests, the organiser left out.
func guestsOfSeries(f *fixture, id string) []string {
	var out []string
	for _, a := range f.series(id).Base.Attendees {
		if !strings.EqualFold(a.Email, imapserver.User) {
			out = append(out, a.Email)
		}
	}
	return out
}

// The editor shows a meeting's first 100 guests and says how many more there are; a save that
// leaves the guests out (the owner changed only the title) keeps every guest, the ones it did not
// show too.
func TestASaveWithoutGuestsKeepsEveryGuest(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	opened := bigMeeting(f, 150)
	e := f.edit(opened, "event")
	if len(e.Attendees) != 100 || e.AttendeesMore != 50 {
		t.Fatalf("the editor shows %d guests and %d more", len(e.Attendees), e.AttendeesMore)
	}
	fields := form(e)
	delete(fields, "guests")
	f.save(opened, "event", fields, map[string]string{"title": "All hands, moved"})
	if got := guestsOfSeries(f, opened.ID); len(got) != 150 {
		t.Errorf("after the save %d guests", len(got))
	}
}

// A save may invite and take off guests by name, without naming every guest: the rest stay.
func TestASaveInvitesAndUninvitesWithoutNamingEveryGuest(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	opened := bigMeeting(f, 120)
	fields := form(f.edit(opened, "event"))
	delete(fields, "guests")
	f.save(opened, "event", fields, map[string]string{"invite": "ny@example.org", "uninvite": "g110@example.org, g0@example.org"})
	got := guestsOfSeries(f, opened.ID)
	if len(got) != 119 || !slices.Contains(got, "ny@example.org") || slices.Contains(got, "g110@example.org") ||
		slices.Contains(got, "g0@example.org") || !slices.Contains(got, "g119@example.org") {
		t.Errorf("after the save %d guests: %v", len(got), got)
	}
}

// guests given empty takes every guest off; given, it is the guests.
func TestAnEmptyGuestsListTakesEveryGuestOff(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	opened := bigMeeting(f, 3)
	f.save(opened, "event", form(f.edit(opened, "event")), map[string]string{"guests": ""})
	if got := guestsOfSeries(f, opened.ID); len(got) != 0 {
		t.Errorf("after the save %v", got)
	}
}

// An event's details carry its first 50 guests and count the rest; asked for all its guests (the
// app's Email attendees), every one comes.
func TestAnEventGivesAllItsGuestsWhenAsked(t *testing.T) {
	f := newFixture(t)
	opened := bigMeeting(f, 120)
	first, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": opened.ID}, "")
	if len(first.Event.Attendees) != 50 || first.Event.AttendeesMore == 0 {
		t.Fatalf("the details carry %d guests, %d more", len(first.Event.Attendees), first.Event.AttendeesMore)
	}
	all, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": opened.ID, "attendees": "all"}, "")
	if len(all.Event.Attendees) != 121 || all.Event.AttendeesMore != 0 {
		t.Errorf("asked for all: %d guests, %d more", len(all.Event.Attendees), all.Event.AttendeesMore)
	}
}
