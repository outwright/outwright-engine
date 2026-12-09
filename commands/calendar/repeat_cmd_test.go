// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"strings"
	"testing"
	"time"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// A repeat given to calendar.create and calendar.update, a whole series moved, and the occurrences
// changed one by one kept unless the change says to drop them.

// starts is the starts of the event's occurrences from the first day to the last (2026 or later),
// as calendar.events lists them, in the fixture's zone.
func (f *fixture) starts(id, first, last string) []time.Time {
	f.t.Helper()
	var out []time.Time
	for _, e := range f.events(map[string]string{"from": first, "to": last}) {
		if e.ID != id {
			continue
		}
		at, err := time.Parse(time.RFC3339, e.Start)
		if err != nil {
			f.t.Fatalf("start %q", e.Start)
		}
		out = append(out, at.In(stockholm))
	}
	return out
}

// A new event repeats as it is told, in the zone it is given.
func TestARepeatingEventIsMade(t *testing.T) {
	f := newFixture(t)
	f.connect()
	id, start, _ := f.created(map[string]string{"title": "Review", "start": "2026-12-01T10:00:00", "zone": sthlm, "repeat": "weekly, 10 times"})
	r := f.series(id).Rule
	if r == nil || r.Freq != model.Weekly || r.Count == nil || *r.Count != 10 || len(r.ByDay) != 1 || r.ByDay[0].Weekday != 2 {
		t.Fatalf("rule %+v", r)
	}
	if start != zonedAt(sthlm, 2026, 12, 1, 10, 0) {
		t.Errorf("start %v", start)
	}
	got := f.starts(id, "2026-12-01", "2027-03-01")
	if len(got) != 10 || got[9].Format(time.DateOnly) != "2027-02-02" {
		t.Errorf("occurrences %v", got)
	}
}

// A weekly repeat on days that do not hold the start begins on the first that does: ten Tuesdays
// from a Friday, no Friday among them.
func TestAWeeklyRepeatStartsOnItsFirstDay(t *testing.T) {
	f := newFixture(t)
	f.connect()
	id, start, end := f.created(map[string]string{"title": "Review", "start": "2026-11-27T10:00:00", "zone": sthlm,
		"repeat": "weekly on tuesday, 10 times"})
	if start != zonedAt(sthlm, 2026, 12, 1, 10, 0) || end != zonedAt(sthlm, 2026, 12, 1, 11, 0) {
		t.Errorf("starts %v – %v", start, end)
	}
	got := f.starts(id, "2026-11-27", "2027-03-01")
	if len(got) != 10 {
		t.Fatalf("occurrences %v", got)
	}
	for _, at := range got {
		if at.Weekday() != time.Tuesday || at.Hour() != 10 {
			t.Errorf("occurrence %v", at)
		}
	}
}

// daily is a stand-up every day at 9 in Stockholm from 20 November 2026, with no changed occurrence.
func (f *fixture) daily() string {
	f.t.Helper()
	f.caldav.PutEvent(object(nil, []string{"UID:daily", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Daily", "RRULE:FREQ=DAILY"}),
		"daily", f.work)
	f.connect()
	return f.seriesID("Daily")
}

// A whole series moved keeps its clock in its own zone, across a change to summer time.
func TestASeriesMovesInItsOwnZone(t *testing.T) {
	f := newFixture(t)
	id := f.daily()
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-11-20T10:00:00"}); err != nil {
		t.Fatal(err)
	}
	if b := f.series(id).Base; b == nil || b.Start != zonedAt(sthlm, 2026, 11, 20, 10, 0) || b.End != zonedAt(sthlm, 2026, 11, 20, 11, 0) {
		t.Fatalf("base %+v", b)
	}
	for _, at := range f.starts(id, "2027-03-26", "2027-03-30") {
		if at.Hour() != 10 {
			t.Errorf("occurrence %v", at)
		}
	}
}

// A repeat replaces a series' rule, and none leaves one event at its first start.
func TestARepeatIsChangedOrRemoved(t *testing.T) {
	f := newFixture(t)
	id := f.daily()
	if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "every weekday"}); err != nil {
		t.Fatal(err)
	}
	if r := f.series(id).Rule; r == nil || r.Freq != model.Weekly || len(r.ByDay) != 5 {
		t.Fatalf("rule %+v", r)
	}
	if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "none"}); err != nil {
		t.Fatal(err)
	}
	s := f.series(id)
	if s.Rule != nil || s.Base == nil || s.Base.Start != zonedAt(sthlm, 2026, 11, 20, 9, 0) {
		t.Errorf("series %+v", s)
	}
	if got := f.starts(id, "2026-11-20", "2026-11-25"); len(got) != 1 {
		t.Errorf("occurrences %v", got)
	}
}

// A single event given a repeat becomes a series from its start.
func TestAnEventIsGivenARepeat(t *testing.T) {
	f := newFixture(t)
	f.connect()
	id, _, _ := f.created(map[string]string{"title": "Gym", "start": "2026-12-01T18:00:00"})
	if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "daily, 3 times"}); err != nil {
		t.Fatal(err)
	}
	if got := f.starts(id, "2026-12-01", "2026-12-10"); len(got) != 3 {
		t.Errorf("occurrences %v", got)
	}
}

// A repeat is the series': one occurrence can't be given one.
func TestARepeatOnOneOccurrenceIsRefused(t *testing.T) {
	f := newFixture(t)
	id := f.daily()
	e := f.on(id, 22)
	_, err := f.run("calendar.update", map[string]string{"id": id, "occurrence": e.Occurrence, "repeat": "weekly"})
	if code(err) != protocol.CodeResolveFailed || faultParam(err) != "repeat" {
		t.Errorf("got %v", err)
	}
}

// A change of a series' times or repeat that would drop its changed occurrences is refused unless
// it says to drop them; a change of its title alone keeps them and needs no say.
func TestASeriesChangeKeepsItsExceptionsUnlessDropped(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(standup(), "standup", f.work)
	f.connect()
	id := f.seriesID("Stand-up")
	before := f.serverObject("UID:standup")
	for _, params := range []map[string]string{
		{"id": id, "start": "2026-11-20T10:00:00"},
		{"id": id, "repeat": "every weekday"},
		{"id": id, "zone": "Europe/London"},
	} {
		_, err := f.run("calendar.update", params)
		if code(err) != protocol.CodeResolveFailed || faultParam(err) != "drop_changes" {
			t.Errorf("%v: %v", params, err)
		}
	}
	if f.serverObject("UID:standup") != before || len(f.series(id).Overrides) != 1 {
		t.Fatal("a refused change changed the series")
	}
	if _, err := f.run("calendar.update", map[string]string{"id": id, "title": "Team stand-up"}); err != nil || len(f.series(id).Overrides) != 1 {
		t.Fatalf("title: %v, overrides %d", err, len(f.series(id).Overrides))
	}
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-11-20T10:00:00", "drop_changes": protocol.BoolYes}); err != nil {
		t.Fatal(err)
	}
	s := f.series(id)
	if len(s.Overrides) != 0 || s.Base == nil || s.Base.Start != zonedAt(sthlm, 2026, 11, 20, 10, 0) {
		t.Errorf("series %+v", s)
	}
	if got := f.starts(id, "2026-11-21", "2026-11-21"); len(got) != 1 || got[0].Hour() != 10 || got[0].Minute() != 0 {
		t.Errorf("the 21st %v", got)
	}
}

// A repeat the calendar can't hold is refused before anything is made.
func TestARepeatTheCalendarCantHold(t *testing.T) {
	f := newFixture(t)
	f.connect()
	f.overGraph()
	_, err := f.run("calendar.create", map[string]string{"title": "Often", "start": "2026-12-01T10:00:00", "repeat": "FREQ=HOURLY;INTERVAL=4;COUNT=3"})
	if code(err) != calendarcmd.CodeRuleUnsupported {
		t.Errorf("got %v", err)
	}
	for _, e := range f.events(map[string]string{"from": "2026-12-01", "to": "2026-12-01"}) {
		if strings.Contains(e.Title, "Often") {
			t.Error("made it")
		}
	}
}

// A repeat that ends before the start it moves to is refused, and nothing is made.
func TestARepeatEndingBeforeItsFirstDayIsRefused(t *testing.T) {
	f := newFixture(t)
	f.connect()
	_, err := f.run("calendar.create", map[string]string{"title": "Review", "start": "2026-11-27T10:00:00", "zone": sthlm,
		"repeat": "weekly on tuesday until 2026-11-30"})
	if code(err) != protocol.CodeResolveFailed || faultParam(err) != "repeat" {
		t.Errorf("got %v", err)
	}
	if got := f.events(map[string]string{"from": "2026-11-27", "to": "2026-12-31"}); len(got) != 0 {
		t.Errorf("made %v", titles(got))
	}
}

// A weekly series moved to another weekday repeats on that day, as the editor moves it: no extra
// first occurrence on the new day before the old ones.
func TestAWeeklySeriesMovedToAnotherDayRepeatsOnIt(t *testing.T) {
	f := newFixture(t)
	f.connect()
	id, _, _ := f.created(map[string]string{"title": "Review", "start": "2026-12-01T10:00:00", "zone": sthlm, "repeat": "weekly"})
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-12-02T10:00:00"}); err != nil {
		t.Fatal(err)
	}
	for _, at := range f.starts(id, "2026-12-01", "2026-12-31") {
		if at.Weekday() != time.Wednesday {
			t.Errorf("occurrence %v", at)
		}
	}
}

// A kept UNTIL takes the start's new kind: an all-day series given times ends in UTC at the end
// of its last day in the zone, so the last day keeps its occurrence.
func TestAKeptUntilFollowsTheStartsKind(t *testing.T) {
	f := newFixture(t)
	f.connect()
	id, _, _ := f.created(map[string]string{"title": "Trip", "start": "2026-12-01", "repeat": "weekly until 2026-12-15"})
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-12-01T22:00:00", "end": "2026-12-01T23:00:00"}); err != nil {
		t.Fatal(err)
	}
	r := f.series(id).Rule
	if r == nil || r.Until == nil || r.Until.Kind != model.TimeUTC {
		t.Fatalf("rule %+v", r)
	}
	if got := f.starts(id, "2026-12-01", "2026-12-31"); len(got) != 3 || got[2].Format(time.DateOnly) != "2026-12-15" {
		t.Errorf("occurrences %v", got)
	}
}

// A series' added dates (RDATE) move with it, and none leaves one event.
func TestASeriesMovesItsAddedDates(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil, []string{"UID:added", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Added",
		"RRULE:FREQ=WEEKLY;BYDAY=FR", at("RDATE", 24, 9, 0)}), "added", f.work)
	f.connect()
	id := f.seriesID("Added")
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-11-20T14:00:00"}); err != nil {
		t.Fatal(err)
	}
	got := f.starts(id, "2026-11-20", "2026-11-28")
	if len(got) != 3 {
		t.Fatalf("occurrences %v", got)
	}
	for _, at := range got {
		if at.Hour() != 14 {
			t.Errorf("occurrence %v", at)
		}
	}
	if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "none"}); err != nil {
		t.Fatal(err)
	}
	if got := f.starts(id, "2026-11-20", "2026-11-28"); len(got) != 1 {
		t.Errorf("after none %v", got)
	}
}

// A zone may be named as Windows names it, and is kept as its IANA name.
func TestAWindowsZoneName(t *testing.T) {
	f := newFixture(t)
	f.connect()
	if _, start, _ := f.created(map[string]string{"title": "Call", "start": "2026-12-01T10:00:00", "zone": "Pacific Standard Time"}); start != zonedAt("America/Los_Angeles", 2026, 12, 1, 10, 0) {
		t.Errorf("start %v", start)
	}
}

// An end alone on a whole series keeps the series' own start, even when its first occurrence was
// moved on its own.
func TestAnEndAloneKeepsTheSeriesStart(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil,
		[]string{"UID:moved", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Moved", "RRULE:FREQ=DAILY"},
		[]string{"UID:moved", at("RECURRENCE-ID", 20, 9, 0), at("DTSTART", 20, 11, 0), at("DTEND", 20, 12, 0), "SUMMARY:Moved"}), "moved", f.work)
	f.connect()
	id := f.seriesID("Moved")
	if _, err := f.run("calendar.update", map[string]string{"id": id, "end": "2026-11-20T10:30:00", "drop_changes": protocol.BoolYes}); err != nil {
		t.Fatal(err)
	}
	if b := f.series(id).Base; b == nil || b.Start != zonedAt(sthlm, 2026, 11, 20, 9, 0) || b.End != zonedAt(sthlm, 2026, 11, 20, 10, 30) {
		t.Errorf("base %+v", b)
	}
}
