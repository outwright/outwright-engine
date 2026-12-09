// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// The port of Tests/OutwrightSyncTests/EventMappingTests.swift.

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

func parseRule(t *testing.T, text string) *model.RecurrenceRule {
	t.Helper()
	r, ok := model.ParseRule(text)
	if !ok {
		t.Fatalf("rule %q", text)
	}
	return &r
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

func TestMapsSeriesWithOverridesAndAlarm(t *testing.T) {
	found := Series(readCalendar(t, weekly))
	if len(found) != 1 {
		t.Fatalf("series: %d", len(found))
	}
	series := found[0]
	if series.UID != "w@example.org" || series.Base == nil {
		t.Fatalf("series: %+v", series)
	}
	base := *series.Base
	if base.Title != "Standup" || base.Start != stockholm(2026, 11, 9, 9) || base.End != stockholm(2026, 11, 9, 9, 30) {
		t.Errorf("base: %+v", base)
	}
	if base.Reminder == nil || *base.Reminder != 10 || base.Sequence != 2 {
		t.Errorf("reminder %v, sequence %d", base.Reminder, base.Sequence)
	}
	if series.Rule == nil || series.Rule.Freq != model.Weekly || series.Rule.Count == nil || *series.Rule.Count != 10 {
		t.Errorf("rule: %+v", series.Rule)
	}
	if len(series.Overrides) != 1 {
		t.Fatalf("overrides: %d", len(series.Overrides))
	}
	o := series.Overrides[0]
	if o.RecurrenceID != stockholm(2026, 11, 16, 9) || o.Details.Title != "Standup (moved)" || o.Details.Start != stockholm(2026, 11, 16, 10) {
		t.Errorf("override: %+v", o)
	}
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

type laid struct {
	hour  int
	title string
}

// laidOut is the hours and titles of the November occurrences of a series, in Stockholm.
func laidOut(t *testing.T, series model.EventSeries) []laid {
	t.Helper()
	zone, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Fatal(err)
	}
	var out []laid
	for _, o := range model.Occurrences(series, time.Unix(1_793_000_000, 0), time.Unix(1_796_000_000, 0), zone) {
		out = append(out, laid{o.Start.In(zone).Hour(), o.Details.Title})
	}
	return out
}

func hours(l []laid) []int {
	var out []int
	for _, x := range l {
		out = append(out, x.hour)
	}
	return out
}

func titles(l []laid) []string {
	var out []string
	for _, x := range l {
		out = append(out, x.title)
	}
	return out
}

// Issue #41: RANGE=THISANDFUTURE moves its own occurrence and every later one.
func TestThisAndFutureMovesEveryLaterOccurrence(t *testing.T) {
	series := firstSeries(t, readCalendar(t, ranged))
	if len(series.Overrides) != 1 || !series.Overrides[0].ThisAndFuture {
		t.Fatalf("overrides: %+v", series.Overrides)
	}
	l := laidOut(t, series)
	if !slices.Equal(hours(l), []int{9, 10, 10}) || !slices.Equal(titles(l), []string{"Sync", "Sync later", "Sync later"}) {
		t.Errorf("laid out: %v", l)
	}
}

func TestPlainRecurrenceIDIsItsOwnOccurrenceOnly(t *testing.T) {
	series := firstSeries(t, readCalendar(t, weekly))
	if len(series.Overrides) != 1 || series.Overrides[0].ThisAndFuture {
		t.Errorf("overrides: %+v", series.Overrides)
	}
}

func recurrenceLines(c ical.Component) []ical.Property {
	var out []ical.Property
	for _, e := range events(c) {
		if p, ok := e.First("RECURRENCE-ID"); ok {
			out = append(out, p)
		}
	}
	return out
}

func lineValues(lines []ical.Property) []string {
	var out []string
	for _, p := range lines {
		out = append(out, p.Value)
	}
	return out
}

// ranges is each line's RANGE, "-" for none.
func ranges(lines []ical.Property) []string {
	var out []string
	for _, p := range lines {
		r, ok := p.LookupParam("RANGE")
		if !ok {
			r = "-"
		}
		out = append(out, r)
	}
	return out
}

func eventWithRecurrence(t *testing.T, c ical.Component, v string) ical.Component {
	t.Helper()
	for _, e := range events(c) {
		if p, ok := e.First("RECURRENCE-ID"); ok && p.Value == v {
			return e
		}
	}
	t.Fatalf("no VEVENT with RECURRENCE-ID %s", v)
	return ical.Component{}
}

func TestEditsKeepARangeAsItCame(t *testing.T) {
	held := readCalendar(t, ranged)
	start := stockholm(2026, 11, 16, 9)
	details := firstSeries(t, held).Overrides[0].Details
	details.Title = "Sync renamed"
	renamed := apply(t, update(details, nil, &start), &held, "r@example.org")
	// The range's own occurrence changes alone: it becomes plain, and the range moves on to the 23rd.
	lines := recurrenceLines(renamed)
	if !slices.Equal(lineValues(lines), []string{"20261116T090000", "20261123T090000"}) || !slices.Equal(ranges(lines), []string{"-", "THISANDFUTURE"}) {
		t.Fatalf("lines: %v %v", lineValues(lines), ranges(lines))
	}
	moved := eventWithRecurrence(t, renamed, "20261123T090000")
	if value(moved, "DTSTART") != "20261123T100000" || value(moved, "DTEND") != "20261123T103000" || value(moved, "SUMMARY") != "Sync later" {
		t.Errorf("moved range: %+v", moved)
	}
	l := laidOut(t, firstSeries(t, renamed))
	if !slices.Equal(hours(l), []int{9, 10, 10}) || !slices.Equal(titles(l), []string{"Sync", "Sync renamed", "Sync later"}) {
		t.Errorf("laid out: %v", l)
	}

	// A "This event" edit of a later occurrence writes a plain override; the range has none left.
	last := stockholm(2026, 11, 23, 9)
	details.Start, details.End = stockholm(2026, 11, 23, 13), stockholm(2026, 11, 23, 13, 30)
	single := apply(t, update(details, nil, &last), &renamed, "r@example.org")
	overrides := firstSeries(t, single).Overrides
	if len(overrides) != 2 || overrides[0].RecurrenceID != start || overrides[1].RecurrenceID != last ||
		overrides[0].ThisAndFuture || overrides[1].ThisAndFuture {
		t.Errorf("overrides: %+v", overrides)
	}
	for _, r := range ranges(recurrenceLines(single)) {
		if r != "-" {
			t.Errorf("a range is left: %s", r)
		}
	}
}

func TestDeletingTheRangeOwnOccurrenceMovesTheRangeOn(t *testing.T) {
	held := readCalendar(t, ranged)
	start := stockholm(2026, 11, 16, 9)
	deleted := apply(t, deleting(&start), &held, "r@example.org")
	lines := recurrenceLines(deleted)
	if !slices.Equal(lineValues(lines), []string{"20261123T090000"}) || !slices.Equal(ranges(lines), []string{"THISANDFUTURE"}) {
		t.Fatalf("lines: %v %v", lineValues(lines), ranges(lines))
	}
	series := firstSeries(t, deleted)
	if !slices.Equal(series.ExDates, []model.EventTime{start}) {
		t.Errorf("exdates: %v", series.ExDates)
	}
	l := laidOut(t, series)
	if !slices.Equal(hours(l), []int{9, 10}) || !slices.Equal(titles(l), []string{"Sync", "Sync later"}) {
		t.Errorf("laid out: %v", l)
	}
}

// twoRanges: from the 16th at 10:00, and from the 23rd at 11:00.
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

func TestSplittingARangeStopsAtTheNextRange(t *testing.T) {
	held := readCalendar(t, twoRanges)
	start := stockholm(2026, 11, 16, 9)
	var details model.EventDetails
	for _, o := range firstSeries(t, held).Overrides {
		if o.RecurrenceID == start {
			details = o.Details
		}
	}
	details.Title = "Sync renamed"
	for _, edit := range []model.EventEdit{update(details, nil, &start), deleting(&start)} {
		written := apply(t, edit, &held, "r@example.org")
		lines := recurrenceLines(written)
		l := laidOut(t, firstSeries(t, written))
		if edit.Kind == model.EditUpdate {
			if !slices.Equal(lineValues(lines), []string{"20261116T090000", "20261123T090000"}) || !slices.Equal(ranges(lines), []string{"-", "THISANDFUTURE"}) {
				t.Errorf("update lines: %v %v", lineValues(lines), ranges(lines))
			}
			if !slices.Equal(titles(l), []string{"Sync", "Sync renamed", "Sync latest"}) {
				t.Errorf("update laid out: %v", l)
			}
		} else {
			if !slices.Equal(lineValues(lines), []string{"20261123T090000"}) || !slices.Equal(ranges(lines), []string{"THISANDFUTURE"}) {
				t.Errorf("delete lines: %v %v", lineValues(lines), ranges(lines))
			}
			if !slices.Equal(titles(l), []string{"Sync", "Sync latest"}) {
				t.Errorf("delete laid out: %v", l)
			}
		}
		latest := eventWithRecurrence(t, written, "20261123T090000")
		if value(latest, "DTSTART") != "20261123T110000" || value(latest, "SUMMARY") != "Sync latest" {
			t.Errorf("latest: %+v", latest)
		}
	}
}

func TestASeriesEditReachesARangeWhereItKeptTheSeriesFields(t *testing.T) {
	var kept []string
	for _, line := range ranged {
		if line == "SUMMARY:Sync later" {
			line = "SUMMARY:Sync"
		}
		kept = append(kept, line)
	}
	for _, c := range []struct {
		lines []string
		title string
	}{{kept, "Daily"}, {ranged, "Sync later"}} {
		held := readCalendar(t, c.lines)
		series := firstSeries(t, held)
		details := *series.Base
		details.Title, details.Place = "Daily", "Room 1"
		written := apply(t, update(details, series.Rule, nil), &held, "r@example.org")
		var rangeEvent ical.Component
		for _, e := range events(written) {
			if _, ok := e.First("RECURRENCE-ID"); ok {
				rangeEvent = e
			}
		}
		if value(rangeEvent, "SUMMARY") != c.title || value(rangeEvent, "LOCATION") != "Room 1" {
			t.Errorf("range: %+v", rangeEvent)
		}
		if r, _ := param(rangeEvent, "RECURRENCE-ID", "RANGE"); r != "THISANDFUTURE" {
			t.Errorf("range lost: %q", r)
		}
		l := laidOut(t, firstSeries(t, written))
		if !slices.Equal(titles(l), []string{"Daily", c.title, c.title}) || !slices.Equal(hours(l), []int{9, 10, 10}) {
			t.Errorf("laid out: %v", l)
		}
	}
}

func TestAnOccurrenceEditRewritesTheOverrideWithTheHighestSequence(t *testing.T) {
	held := readCalendar(t, []string{
		"BEGIN:VCALENDAR",
		"BEGIN:VEVENT", "UID:r@example.org", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
		"DTEND;TZID=Europe/Stockholm:20261109T093000", "RRULE:FREQ=WEEKLY;COUNT=3", "SUMMARY:Sync", "END:VEVENT",
		"BEGIN:VEVENT", "UID:r@example.org", "RECURRENCE-ID;TZID=Europe/Stockholm:20261116T090000",
		"SEQUENCE:1", "DTSTART;TZID=Europe/Stockholm:20261116T100000",
		"DTEND;TZID=Europe/Stockholm:20261116T103000", "SUMMARY:Old", "END:VEVENT",
		"BEGIN:VEVENT", "UID:r@example.org", "RECURRENCE-ID;TZID=Europe/Stockholm:20261116T090000",
		"SEQUENCE:2", "DTSTART;TZID=Europe/Stockholm:20261116T110000",
		"DTEND;TZID=Europe/Stockholm:20261116T113000", "SUMMARY:New", "END:VEVENT",
		"END:VCALENDAR",
	})
	start := stockholm(2026, 11, 16, 9)
	series := firstSeries(t, held)
	if l := laidOut(t, series); !slices.Equal(titles(l), []string{"Sync", "New", "Sync"}) {
		t.Fatalf("laid out: %v", l)
	}
	var details model.EventDetails
	for _, o := range series.Overrides {
		if o.Details.Title == "New" {
			details = o.Details
		}
	}
	details.Title = "Renamed"
	written := apply(t, update(details, nil, &start), &held, "r@example.org")
	l := laidOut(t, firstSeries(t, written))
	if !slices.Equal(titles(l), []string{"Sync", "Renamed", "Sync"}) || !slices.Equal(hours(l), []int{9, 11, 9}) {
		t.Errorf("laid out: %v", l)
	}
	// The lower SEQUENCE's copy of the occurrence goes: one VEVENT per RECURRENCE-ID.
	var copies []string
	for _, e := range events(written) {
		if value(e, "RECURRENCE-ID") == "20261116T090000" {
			copies = append(copies, value(e, "SUMMARY"))
		}
	}
	if !slices.Equal(copies, []string{"Renamed"}) {
		t.Errorf("copies: %v", copies)
	}
}

func TestAlarmAfterStartOrAbsoluteIsKeptButNotShown(t *testing.T) {
	series := firstSeries(t, readCalendar(t, []string{
		"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:a@example.org", "DTSTART:20261109T090000Z",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER;VALUE=DATE-TIME:20261109T080000Z", "END:VALARM",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER;RELATED=END:-PT5M", "END:VALARM",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:PT5M", "END:VALARM",
		"BEGIN:VALARM", "ACTION:AUDIO", "TRIGGER:-P1DT2H", "END:VALARM",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM",
		"END:VEVENT", "END:VCALENDAR",
	}))
	if series.Base.Reminder == nil || *series.Base.Reminder != 26*60 {
		t.Errorf("reminder: %v", series.Base.Reminder)
	}
	if series.Base.End != model.UTCTime(time.Unix(1_794_214_800, 0)) {
		t.Errorf("end: %+v", series.Base.End)
	}
}

func TestOutlookInvitationTimesResolve(t *testing.T) {
	// An invitation as a common desktop client writes it: a Windows zone name with its own VTIMEZONE.
	series := firstSeries(t, readCalendar(t, []string{
		"BEGIN:VCALENDAR", "METHOD:REQUEST", "PRODID:-//Example Corp//Desktop Mail//EN", "VERSION:2.0",
		"BEGIN:VTIMEZONE", "TZID:W. Europe Standard Time",
		"BEGIN:STANDARD", "DTSTART:16010101T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100",
		"RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=10", "END:STANDARD",
		"BEGIN:DAYLIGHT", "DTSTART:16010101T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200",
		"RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=3", "END:DAYLIGHT",
		"END:VTIMEZONE",
		"BEGIN:VEVENT",
		"ORGANIZER;CN=Boss:mailto:boss@example.org",
		"ATTENDEE;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION;RSVP=TRUE;CN=Göran:mailto:jk@example.org",
		"SUMMARY;LANGUAGE=sv-SE:Planering", "DTSTART;TZID=W. Europe Standard Time:20261110T140000",
		"DTEND;TZID=W. Europe Standard Time:20261110T150000", "UID:040000008200E00074C5B7101A82E008",
		"SEQUENCE:0", "STATUS:CONFIRMED", "TRANSP:OPAQUE",
		"X-EXAMPLE-BUSYSTATUS:TENTATIVE",
		"BEGIN:VALARM", "DESCRIPTION:REMINDER", "TRIGGER;RELATED=START:-PT15M", "ACTION:DISPLAY", "END:VALARM",
		"END:VEVENT", "END:VCALENDAR",
	}))
	base := *series.Base
	if base.Start != model.Zoned(wall(2026, 11, 10, 14), "Europe/Berlin") {
		t.Errorf("start: %+v", base.Start)
	}
	if at, ok := base.Start.Instant(time.UTC, nil); !ok || at.Unix() != 1_794_315_600 {
		t.Errorf("instant: %v", at)
	}
	if base.Organizer != "boss@example.org" || base.Reminder == nil || *base.Reminder != 15 {
		t.Errorf("organizer %q reminder %v", base.Organizer, base.Reminder)
	}
	if model.IsOrganizer(base, []string{"jk@example.org"}) {
		t.Error("the owner is not the organizer")
	}
	own, ok := model.OwnAttendee(base, []string{"jk@example.org"})
	if !ok || own.Response != model.ResponseNeedsAction || !own.RSVP || own.Name != "Göran" {
		t.Errorf("own: %+v", own)
	}
}

func TestAllDayAndDurationAndFloatingRead(t *testing.T) {
	byUID := map[string]model.EventSeries{}
	for _, s := range Series(readCalendar(t, []string{
		"BEGIN:VCALENDAR",
		"BEGIN:VEVENT", "UID:d@example.org", "DTSTART;VALUE=DATE:20261224", "SUMMARY:Holiday", "END:VEVENT",
		"BEGIN:VEVENT", "UID:f@example.org", "DTSTART:20261109T090000", "DURATION:PT1H30M", "END:VEVENT",
		"BEGIN:VEVENT", "UID:x@example.org", "DTSTART;TZID=Nowhere/Unknown:20261109T090000", "END:VEVENT",
		"BEGIN:VEVENT", "UID:bad@example.org", "DTSTART:not-a-time", "END:VEVENT",
		"END:VCALENDAR",
	})) {
		if _, seen := byUID[s.UID]; !seen {
			byUID[s.UID] = s
		}
	}
	if d := byUID["d@example.org"].Base; d == nil || d.Start != model.DateOnly(2026, 12, 24) || d.End != model.DateOnly(2026, 12, 25) {
		t.Errorf("all day: %+v", d)
	}
	if f := byUID["f@example.org"].Base; f == nil || f.End != model.Floating(wall(2026, 11, 9, 10, 30)) {
		t.Errorf("duration: %+v", f)
	}
	if x := byUID["x@example.org"].Base; x == nil || x.Start != model.Floating(wall(2026, 11, 9, 9)) {
		t.Errorf("unknown zone: %+v", x)
	}
	if bad, ok := byUID["bad@example.org"]; ok && bad.Base != nil {
		t.Errorf("unreadable start: %+v", bad)
	}
}

func TestDurationHoursAreExactAcrossTheClockChange(t *testing.T) {
	// Stockholm moves its clocks from 02:00 to 03:00 on 28 March 2027.
	found := Series(readCalendar(t, []string{
		"BEGIN:VCALENDAR",
		"BEGIN:VEVENT", "UID:h@example.org", "DTSTART;TZID=Europe/Stockholm:20270328T013000", "DURATION:PT2H",
		"END:VEVENT",
		"BEGIN:VEVENT", "UID:d@example.org", "DTSTART;TZID=Europe/Stockholm:20270327T013000", "DURATION:P1D",
		"END:VEVENT",
		"END:VCALENDAR",
	}))
	for _, s := range found {
		switch s.UID {
		case "h@example.org":
			start, ok1 := s.Base.Start.Instant(time.UTC, nil)
			end, ok2 := s.Base.End.Instant(time.UTC, nil)
			if !ok1 || !ok2 || end.Sub(start) != 2*time.Hour {
				t.Errorf("hours: %v to %v", start, end)
			}
		case "d@example.org":
			// A day is nominal: the same wall time the next day.
			if s.Base.End != stockholm(2027, 3, 28, 1, 30) {
				t.Errorf("day: %+v", s.Base.End)
			}
		}
	}
	if len(found) != 2 {
		t.Errorf("series: %d", len(found))
	}
}

func TestWrittenZoneMatchesTheSystemInLaterYears(t *testing.T) {
	for _, id := range []string{"Europe/Stockholm", "America/New_York", "Australia/Sydney", "Asia/Jerusalem", "Asia/Tokyo"} {
		zone, ok := VTimezone(id, 2026)
		if !ok {
			t.Fatalf("%s: no VTIMEZONE", id)
		}
		rules, ok := Zones(ical.Component{Name: "VCALENDAR", Components: []ical.Component{zone}})[id]
		if !ok {
			t.Fatalf("%s: not read back", id)
		}
		// Around the months the clocks change in, here and south of the equator.
		for _, year := range []int{2031, 2045} {
			for _, month := range []int{3, 4, 10, 11} {
				for _, day := range []int{1, 15, 29} {
					own, ok1 := model.Zoned(wall(year, month, day, 12), "Own").Instant(time.UTC, map[string]model.ZoneRules{"Own": rules})
					system, ok2 := model.Zoned(wall(year, month, day, 12), id).Instant(time.UTC, nil)
					if !ok1 || !ok2 || !own.Equal(system) {
						t.Errorf("%s %d-%d-%d: %v, the system %v", id, year, month, day, own, system)
					}
				}
			}
		}
	}
}

func TestDurationEndingInTheRepeatedHourIsExact(t *testing.T) {
	// Stockholm turns 03:00 back to 02:00 on 25 October 2026: the hour from 02:00 comes twice. An
	// hour from the first 02:30 ends at the second.
	start := stockholm(2026, 10, 25, 2, 30)
	end := adding(0, 3_600, start, nil)
	first, ok1 := start.Instant(time.UTC, nil)
	last, ok2 := end.Instant(time.UTC, nil)
	if !ok1 || !ok2 || last.Sub(first) != time.Hour {
		t.Errorf("%v to %v", first, last)
	}
}

// fourthSundayZone is a made-up zone at +1 that keeps +2 from the fourth Sunday of March to the
// fourth Sunday of October, both at 01:00 UTC.
func fourthSunday(year int, month time.Month) time.Time {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	day := 1 + (7-int(first.Weekday()))%7 + 21
	return time.Date(year, month, day, 1, 0, 0, 0, time.UTC)
}

func fourthSundayOffset(at time.Time) int {
	year := at.UTC().Year()
	if !at.Before(fourthSunday(year, time.March)) && at.Before(fourthSunday(year, time.October)) {
		return 7_200
	}
	return 3_600
}

var fourthSundaySource = zoneSource{
	offset:     fourthSundayOffset,
	isDaylight: func(at time.Time) bool { return fourthSundayOffset(at) == 7_200 },
	next: func(at time.Time) (time.Time, bool) {
		year := at.UTC().Year()
		for _, c := range []time.Time{fourthSunday(year, time.March), fourthSunday(year, time.October), fourthSunday(year+1, time.March), fourthSunday(year+1, time.October)} {
			if c.After(at) {
				return c, true
			}
		}
		return time.Time{}, false
	},
}

func TestWrittenZoneFollowsAFourthSundayRuleInOtherYears(t *testing.T) {
	zone, ok := vtimezoneFrom("Test/Fourth", 2026, fourthSundaySource)
	if !ok {
		t.Fatal("no VTIMEZONE")
	}
	rules, ok := Zones(ical.Component{Name: "VCALENDAR", Components: []ical.Component{zone}})["Test/Fourth"]
	if !ok {
		t.Fatal("not read back")
	}
	utcHour := func(year, month, day int) int {
		at, ok := model.Zoned(wall(year, month, day, 12), "Test/Fourth").Instant(time.UTC, map[string]model.ZoneRules{"Test/Fourth": rules})
		if !ok {
			return -1
		}
		return at.Hour()
	}
	for _, c := range []struct{ year, month, day, hour int }{
		// 2026: the change back is on 25 October (the fourth Sunday, and the last).
		{2026, 10, 24, 10}, {2026, 10, 26, 11},
		// 2028: the fourth Sunday is 22 October, the last is the 29th.
		{2028, 10, 21, 10}, {2028, 10, 25, 11},
		// 2028: daylight from 26 March (the fourth Sunday).
		{2028, 3, 25, 11}, {2028, 3, 27, 10},
	} {
		if got := utcHour(c.year, c.month, c.day); got != c.hour {
			t.Errorf("%d-%d-%d: %d, want %d", c.year, c.month, c.day, got, c.hour)
		}
	}
	// The written zone gives what the source does.
	for _, d := range [][3]int{{2026, 7, 1}, {2030, 1, 15}, {2031, 10, 27}, {2029, 3, 24}} {
		local := utcHour(d[0], d[1], d[2])
		instant := time.Date(d[0], time.Month(d[1]), d[2], local, 0, 0, 0, time.UTC)
		if fourthSundayOffset(instant)/3_600 != 12-local {
			t.Errorf("%v: %d", d, local)
		}
	}
}

func TestCreateWritesUidTimezoneAndAlarm(t *testing.T) {
	reminder := 15
	details := model.EventDetails{
		Title: "Lunch, with Bo", Place: "Café", Notes: "Line one\nline two",
		Start: stockholm(2026, 11, 12, 12), End: stockholm(2026, 11, 12, 13), Reminder: &reminder,
		Attendees: []model.Attendee{{Email: "bo@example.org", Name: "Bo"}},
	}
	count := 3
	rule := model.RecurrenceRule{Freq: model.Weekly, Interval: 1, Count: &count, WeekStart: 1}
	made := apply(t, creating(details, &rule), nil, "")
	if value(made, "PRODID") != "-//Outwright//Outwright//EN" || value(made, "VERSION") != "2.0" {
		t.Errorf("calendar: %+v", made.Properties)
	}
	event := events(made)[0]
	uid := value(event, "UID")
	if rest, ok := strings.CutPrefix(uid, "urn:uuid:"); !ok || !isUUID(rest) {
		t.Errorf("uid: %q", uid)
	}
	if !strings.HasSuffix(value(event, "DTSTAMP"), "Z") {
		t.Errorf("dtstamp: %q", value(event, "DTSTAMP"))
	}
	if z, _ := param(event, "DTSTART", "TZID"); z != "Europe/Stockholm" {
		t.Errorf("tzid: %q", z)
	}
	if value(event, "ORGANIZER") != "mailto:jk@example.org" {
		t.Errorf("organizer: %q", value(event, "ORGANIZER"))
	}
	var zone ical.Component
	for _, c := range made.Components {
		if c.Name == "VTIMEZONE" {
			zone = c
		}
	}
	if value(zone, "TZID") != "Europe/Stockholm" {
		t.Fatalf("zone: %+v", zone)
	}
	names := map[string]bool{}
	for _, c := range zone.Components {
		names[c.Name] = true
	}
	if !names["STANDARD"] || !names["DAYLIGHT"] || len(names) != 2 {
		t.Errorf("observances: %v", names)
	}

	// Read back, it is the event that was made.
	series := firstSeries(t, made)
	b := series.Base
	if series.UID != uid || b.Title != details.Title || b.Place != details.Place || b.Notes != details.Notes ||
		b.Start != details.Start || b.End != details.End || b.Reminder == nil || *b.Reminder != 15 ||
		len(b.Attendees) != 1 || b.Attendees[0].Email != "bo@example.org" {
		t.Errorf("read back: %+v", series)
	}
	if series.Rule == nil || series.Rule.String() != rule.String() {
		t.Errorf("rule: %+v", series.Rule)
	}
	// The VTIMEZONE written gives the same instants as the system's zone.
	rules := series.Zones["Europe/Stockholm"]
	for _, month := range []int{1, 4, 7, 10, 12} {
		own, _ := model.Zoned(wall(2027, month, 15, 9), "Own").Instant(time.UTC, map[string]model.ZoneRules{"Own": rules})
		system, _ := stockholm(2027, month, 15, 9).Instant(time.UTC, nil)
		if !own.Equal(system) {
			t.Errorf("month %d: %v, the system %v", month, own, system)
		}
	}
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdef", r) {
				return false
			}
		}
	}
	return true
}

func TestCreateWithoutPeopleHasNoOrganizer(t *testing.T) {
	details := model.EventDetails{Title: "Alone", Start: model.DateOnly(2026, 11, 12), End: model.DateOnly(2026, 11, 13)}
	made := apply(t, creating(details, nil), nil, "")
	event := events(made)[0]
	if _, ok := event.First("ORGANIZER"); ok {
		t.Error("an organizer without people")
	}
	if v, _ := param(event, "DTSTART", "VALUE"); v != "DATE" {
		t.Errorf("value: %q", v)
	}
	for _, c := range made.Components {
		if c.Name == "VTIMEZONE" {
			t.Error("a VTIMEZONE for an all-day event")
		}
	}
	if len(event.Components) != 0 {
		t.Errorf("components: %+v", event.Components)
	}
}

func TestOccurrenceEditWritesRecurrenceIdEvent(t *testing.T) {
	held := readCalendar(t, weekly)
	recurrence := stockholm(2026, 11, 23, 9)
	moved := *firstSeries(t, held).Base
	moved.Title = "Standup at noon"
	moved.Start, moved.End = stockholm(2026, 11, 23, 12), stockholm(2026, 11, 23, 12, 30)
	edited := apply(t, update(moved, nil, &recurrence), &held, "w@example.org")
	if n := len(events(edited)); n != 3 {
		t.Fatalf("events: %d", n)
	}
	series := firstSeries(t, edited)
	if series.Rule == nil || series.Rule.String() != parseRule(t, "FREQ=WEEKLY;COUNT=10").String() || series.Base.Title != "Standup" {
		t.Errorf("series: %+v", series)
	}
	var override *model.EventOverride
	for i := range series.Overrides {
		if series.Overrides[i].RecurrenceID == recurrence {
			override = &series.Overrides[i]
		}
	}
	if override == nil || override.Details.Title != "Standup at noon" || override.Details.Start != moved.Start {
		t.Fatalf("override: %+v", override)
	}
	// The override starts from the series event: its alarm comes along.
	if override.Details.Reminder == nil || *override.Details.Reminder != 10 {
		t.Errorf("reminder: %v", override.Details.Reminder)
	}
	written := eventWithRecurrence(t, edited, "20261123T090000")
	if _, ok := written.First("RRULE"); ok {
		t.Error("an RRULE on the override")
	}
	if z, _ := param(written, "RECURRENCE-ID", "TZID"); z != "Europe/Stockholm" {
		t.Errorf("tzid: %q", z)
	}

	// Edited again, the same override is replaced, not doubled.
	moved.Title = "Standup again"
	again := apply(t, update(moved, nil, &recurrence), &edited, "w@example.org")
	if n := len(events(again)); n != 3 {
		t.Errorf("events: %d", n)
	}
	for _, o := range firstSeries(t, again).Overrides {
		if o.RecurrenceID == recurrence && o.Details.Title != "Standup again" {
			t.Errorf("override: %+v", o)
		}
	}
}

func TestOccurrenceDeleteAddsExdate(t *testing.T) {
	held := readCalendar(t, weekly)
	moved, other := stockholm(2026, 11, 16, 9), stockholm(2026, 11, 30, 9)
	edited := Apply(deleting(&moved), &held, "w@example.org", []string{"jk@example.org"})
	edited = apply(t, deleting(&other), &edited, "w@example.org")
	series := firstSeries(t, edited)
	if !slices.Equal(series.ExDates, []model.EventTime{moved, other}) {
		t.Errorf("exdates: %v", series.ExDates)
	}
	// The override of the deleted occurrence goes with it.
	if len(series.Overrides) != 0 || len(events(edited)) != 1 || series.Base.Sequence != 4 {
		t.Errorf("series: %+v", series)
	}
}

func TestSeriesTimeChangeRemovesOverrides(t *testing.T) {
	held := readCalendar(t, weekly)
	renamed := *firstSeries(t, held).Base
	renamed.Title = "Daily sync"
	titled := apply(t, update(renamed, parseRule(t, "FREQ=WEEKLY;COUNT=10"), nil), &held, "w@example.org")
	// A new title keeps the moved occurrence.
	if s := firstSeries(t, titled); len(s.Overrides) != 1 || s.Base.Sequence != 3 {
		t.Errorf("titled: %+v", s)
	}
	later := renamed
	later.Start, later.End = stockholm(2026, 11, 9, 10), stockholm(2026, 11, 9, 10, 30)
	moved := apply(t, update(later, parseRule(t, "FREQ=WEEKLY;COUNT=10"), nil), &titled, "w@example.org")
	if s := firstSeries(t, moved); len(s.Overrides) != 0 || s.Base.Start != later.Start || len(events(moved)) != 1 {
		t.Errorf("moved: %+v", s)
	}
	count := 5
	daily := model.RecurrenceRule{Freq: model.Daily, Interval: 1, Count: &count, WeekStart: 1}
	again := apply(t, update(later, &daily, nil), &titled, "w@example.org")
	if s := firstSeries(t, again); len(s.Overrides) != 0 || s.Rule == nil || s.Rule.String() != daily.String() {
		t.Errorf("daily: %+v", s)
	}
}

func TestEditKeepsUnknownPropertiesAndAlarms(t *testing.T) {
	held := readCalendar(t, []string{
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Other//EN", "METHOD:PUBLISH",
		"BEGIN:VEVENT", "UID:k@example.org", "DTSTAMP:20261101T080000Z", "DTSTART:20261109T090000Z",
		"DTEND:20261109T100000Z", "SUMMARY:Old", "X-OTHER-APP-COLOR:teal",
		"ORGANIZER;CN=Göran;SCHEDULE-AGENT=SERVER:mailto:jk@example.org",
		"ATTENDEE;CN=Bo;PARTSTAT=ACCEPTED;ROLE=OPT-PARTICIPANT;SCHEDULE-STATUS=2.0:mailto:bo@example.org",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER;VALUE=DATE-TIME:20261109T070000Z", "END:VALARM",
		"BEGIN:VALARM", "ACTION:AUDIO", "TRIGGER:-PT15M", "X-ALARM-SOUND:bell", "END:VALARM",
		"END:VEVENT",
		"BEGIN:VTODO", "UID:t@example.org", "SUMMARY:A task", "END:VTODO",
		"END:VCALENDAR",
	})
	details := *firstSeries(t, held).Base
	details.Title = "New"
	edited := apply(t, update(details, nil, nil), &held, "k@example.org")
	event := events(edited)[0]
	summary, _ := event.First("SUMMARY")
	if summary.Text() != "New" || value(event, "X-OTHER-APP-COLOR") != "teal" || value(event, "DTSTAMP") != "20261101T080000Z" ||
		value(event, "DTSTART") != "20261109T090000Z" || value(event, "SEQUENCE") != "1" {
		t.Errorf("event: %+v", event.Properties)
	}
	if a, _ := param(event, "ORGANIZER", "SCHEDULE-AGENT"); a != "SERVER" {
		t.Errorf("schedule agent: %q", a)
	}
	for name, want := range map[string]string{"PARTSTAT": "ACCEPTED", "ROLE": "OPT-PARTICIPANT", "SCHEDULE-STATUS": "2.0"} {
		if got, _ := param(event, "ATTENDEE", name); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if len(event.Components) != 2 || value(event.Components[1], "X-ALARM-SOUND") != "bell" {
		t.Errorf("alarms: %+v", event.Components)
	}
	if value(edited, "METHOD") != "PUBLISH" {
		t.Error("METHOD lost")
	}
	if !slices.ContainsFunc(edited.Components, func(c ical.Component) bool { return c.Name == "VTODO" }) {
		t.Error("VTODO lost")
	}

	// A new reminder changes the shown alarm only.
	thirty := 30
	details.Reminder = &thirty
	reminded := apply(t, update(details, nil, nil), &edited, "k@example.org")
	alarms := events(reminded)[0].Components
	var triggers []string
	for _, a := range alarms {
		triggers = append(triggers, value(a, "TRIGGER"))
	}
	if !slices.Equal(triggers, []string{"20261109T070000Z", "-PT30M"}) || value(alarms[len(alarms)-1], "X-ALARM-SOUND") != "bell" {
		t.Errorf("alarms: %+v", alarms)
	}
}

func TestPeopleAddedGetOrganizerAndKeepKnownLines(t *testing.T) {
	held := readCalendar(t, []string{
		"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:p@example.org", "DTSTART:20261109T090000Z",
		"DTEND:20261109T100000Z", "SUMMARY:Plan", "END:VEVENT", "END:VCALENDAR",
	})
	details := *firstSeries(t, held).Base
	details.Attendees = []model.Attendee{{Email: "bo@example.org", Name: "Bo"}}
	invited := apply(t, update(details, nil, nil), &held, "p@example.org")
	event := events(invited)[0]
	if value(event, "ORGANIZER") != "mailto:jk@example.org" || value(event, "ATTENDEE") != "mailto:bo@example.org" {
		t.Errorf("event: %+v", event.Properties)
	}
	if cn, _ := param(event, "ATTENDEE", "CN"); cn != "Bo" {
		t.Errorf("cn: %q", cn)
	}
	details.Attendees = nil
	alone := events(apply(t, update(details, nil, nil), &invited, "p@example.org"))[0]
	for _, name := range []string{"ORGANIZER", "ATTENDEE"} {
		if _, ok := alone.First(name); ok {
			t.Errorf("%s left", name)
		}
	}
}

// Writing a rule back keeps every part it was read with: seconds, RFC 7529's scale and skip, and
// parts this app does not know, as they came.
func TestARuleIsWrittenBackWithEveryPart(t *testing.T) {
	for _, text := range []string{
		"FREQ=MONTHLY;RSCALE=GREGORIAN;SKIP=FORWARD;INTERVAL=2;COUNT=5;BYMONTHDAY=31;BYHOUR=9;BYMINUTE=30;" +
			"BYSECOND=15,45;X-OWN=Mixed-Case;X-TWO=a,b",
		"FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=BACKWARD",
		"FREQ=WEEKLY;X-FIRST=1;BYDAY=MO;X-SECOND=2;WKST=SU",
	} {
		rule := parseRule(t, text)
		written := rule.String()
		got, want := strings.Split(written, ";"), strings.Split(text, ";")
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s written as %s", text, written)
		}
		if again := parseRule(t, written); !reflect.DeepEqual(*again, *rule) {
			t.Errorf("%s read back as %+v", written, again)
		}
	}
}
