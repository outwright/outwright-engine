// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightModelTests/RecurrenceTests.swift, with CalendarTestSupport.swift's
// helpers.

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

var (
	calStockholm = mustZone("Europe/Stockholm")
	calNewYork   = mustZone("America/New_York")
)

// calWall is a wall time: year, month, day and optionally hour and minute.
func calWall(year, month, day int, hm ...int) CivilTime {
	c := CivilTime{Year: year, Month: month, Day: day}
	if len(hm) > 0 {
		c.Hour = hm[0]
	}
	if len(hm) > 1 {
		c.Minute = hm[1]
	}
	return c
}

// calInstant is a wall time in Stockholm as an instant.
func calInstant(year, month, day int, hm ...int) time.Time {
	return calInstantIn(calStockholm, year, month, day, hm...)
}

func calInstantIn(loc *time.Location, year, month, day int, hm ...int) time.Time {
	c := calWall(year, month, day, hm...)
	return time.Date(c.Year, time.Month(c.Month), c.Day, c.Hour, c.Minute, 0, 0, loc)
}

// calLocal is an instant's wall time in a zone, without seconds.
func calLocal(t time.Time, loc *time.Location) CivilTime {
	l := t.In(loc)
	return CivilTime{Year: l.Year(), Month: int(l.Month()), Day: l.Day(), Hour: l.Hour(), Minute: l.Minute()}
}

func calDetails(start, end EventTime, title string) EventDetails {
	return EventDetails{Title: title, Start: start, End: end}
}

// calHour is a one-hour event at a wall time in a zone (Stockholm when zone is empty).
func calHour(c CivilTime, zone, title string) EventDetails {
	if zone == "" {
		zone = "Europe/Stockholm"
	}
	if title == "" {
		title = "Standup"
	}
	end := c
	end.Hour++
	return calDetails(Zoned(c, zone), Zoned(end, zone), title)
}

func calSeries(base *EventDetails, rule string) EventSeries {
	s := EventSeries{UID: "uid@example.org", Base: base}
	if rule != "" {
		if r, ok := ParseRule(rule); ok {
			s.Rule = &r
		}
	}
	return s
}

func ptr[T any](v T) *T { return &v }

func stockholmAt(c CivilTime) EventTime { return Zoned(c, "Europe/Stockholm") }

var november = struct{ from, to time.Time }{calInstant(2026, 11, 1), calInstant(2026, 12, 1)}

func expandIn(s EventSeries, from, to time.Time) []Occurrence {
	return Occurrences(s, from, to, calStockholm)
}

func mondays(extra func(*EventSeries)) []Occurrence {
	s := calSeries(ptr(calHour(calWall(2026, 11, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO")
	if extra != nil {
		extra(&s)
	}
	return expandIn(s, november.from, november.to)
}

func days(found []Occurrence) []int {
	var out []int
	for _, o := range found {
		out = append(out, calLocal(o.Start, calStockholm).Day)
	}
	return out
}

func hours(found []Occurrence) []int {
	var out []int
	for _, o := range found {
		out = append(out, calLocal(o.Start, calStockholm).Hour)
	}
	return out
}

func titles(found []Occurrence) []string {
	var out []string
	for _, o := range found {
		out = append(out, o.Details.Title)
	}
	return out
}

func starts(found []Occurrence) []time.Time {
	var out []time.Time
	for _, o := range found {
		out = append(out, o.Start)
	}
	return out
}

func sameInstants(a, b []time.Time) bool {
	return slices.EqualFunc(a, b, func(x, y time.Time) bool { return x.Equal(y) })
}

func TestASingleEventIsOneOccurrence(t *testing.T) {
	found := expandIn(calSeries(ptr(calHour(calWall(2026, 11, 9, 9), "", "")), ""), november.from, november.to)
	if len(found) != 1 || !found[0].Start.Equal(calInstant(2026, 11, 9, 9)) || !found[0].End.Equal(calInstant(2026, 11, 9, 10)) || found[0].AllDayStart != 0 {
		t.Fatalf("got %+v", found)
	}
}

func TestAnAllDayEventCoversItsDays(t *testing.T) {
	christmas := calDetails(DateOnly(2026, 12, 24), DateOnly(2026, 12, 26), "Christmas")
	found := expandIn(calSeries(&christmas, ""), calInstant(2026, 12, 1), calInstant(2027, 1, 1))
	if len(found) != 1 {
		t.Fatalf("got %d", len(found))
	}
	o := found[0]
	if o.AllDayStart != 20261224 || o.AllDayEnd != 20261226 || !o.Start.Equal(calInstant(2026, 12, 24)) || !o.End.Equal(calInstant(2026, 12, 26)) {
		t.Fatalf("got %+v", o)
	}
}

func TestAWeeklySeriesKeepsLocalTimeAcrossDST(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 3, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO;COUNT=12")
	found := expandIn(s, calInstant(2026, 3, 1), calInstant(2026, 7, 1))
	if len(found) != 12 {
		t.Fatalf("got %d", len(found))
	}
	for _, o := range found {
		if calLocal(o.Start, calStockholm).Hour != 9 {
			t.Errorf("local hour of %v", o.Start)
		}
		want := 7
		if o.Start.Before(calInstant(2026, 3, 29, 3)) {
			want = 8
		}
		if o.Start.UTC().Hour() != want {
			t.Errorf("UTC hour of %v", o.Start)
		}
	}
}

func TestMonthlyLastFridayAndYearlyByMonth(t *testing.T) {
	monthly := calSeries(ptr(calHour(calWall(2026, 1, 30, 10), "", "")), "FREQ=MONTHLY;BYDAY=-1FR")
	fridays := days(expandIn(monthly, calInstant(2026, 1, 1), calInstant(2027, 1, 1)))
	if !slices.Equal(fridays, []int{30, 27, 27, 24, 29, 26, 31, 28, 25, 30, 27, 25}) {
		t.Errorf("fridays %v", fridays)
	}
	yearly := calSeries(ptr(calHour(calWall(2026, 6, 1, 10), "", "")), "FREQ=YEARLY;BYMONTH=6;BYMONTHDAY=1")
	var years []int
	for _, o := range expandIn(yearly, calInstant(2026, 1, 1), calInstant(2029, 1, 1)) {
		l := calLocal(o.Start, calStockholm)
		years = append(years, l.Year)
		if l.Month != 6 || l.Day != 1 || l.Hour != 10 {
			t.Errorf("got %+v", l)
		}
	}
	if !slices.Equal(years, []int{2026, 2027, 2028}) {
		t.Errorf("years %v", years)
	}
}

func TestCountAndUntilEndTheSeries(t *testing.T) {
	counted := calSeries(ptr(calHour(calWall(2026, 11, 1, 9), "", "")), "FREQ=DAILY;COUNT=3")
	if n := len(expandIn(counted, november.from, november.to)); n != 3 {
		t.Errorf("counted %d", n)
	}
	until := calSeries(ptr(calHour(calWall(2026, 11, 1, 9), "", "")), "FREQ=DAILY;UNTIL=20261105T235959Z")
	if d := days(expandIn(until, november.from, november.to)); !slices.Equal(d, []int{1, 2, 3, 4, 5}) {
		t.Errorf("until %v", d)
	}
}

func TestAnOverrideReplacesItsOccurrence(t *testing.T) {
	moved := calHour(calWall(2026, 11, 16, 13), "", "Moved")
	found := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 11, 16, 9)), Details: moved}}
	})
	if len(found) != 5 {
		t.Fatalf("got %d", len(found))
	}
	var that []Occurrence
	for _, o := range found {
		if calLocal(o.Start, calStockholm).Day == 16 {
			that = append(that, o)
		}
	}
	if len(that) != 1 || calLocal(that[0].Start, calStockholm).Hour != 13 || that[0].Details.Title != "Moved" {
		t.Fatalf("got %+v", that)
	}
}

func TestDuplicateOverridesKeepTheHighestSequence(t *testing.T) {
	id := stockholmAt(calWall(2026, 11, 16, 9))
	moved := func(title string, sequence int) EventDetails {
		d := calHour(calWall(2026, 11, 16, 13), "", title)
		d.Sequence = sequence
		return d
	}
	on16 := func(found []Occurrence) []string {
		var out []string
		for _, o := range found {
			if calLocal(o.Start, calStockholm).Day == 16 {
				out = append(out, o.Details.Title)
			}
		}
		return out
	}
	highest := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{{RecurrenceID: id, Details: moved("New", 2)}, {RecurrenceID: id, Details: moved("Old", 1)}}
	})
	if got := on16(highest); !slices.Equal(got, []string{"New"}) {
		t.Errorf("highest %v", got)
	}
	tie := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{{RecurrenceID: id, Details: moved("First", 1)}, {RecurrenceID: id, Details: moved("Later", 1)}}
	})
	if got := on16(tie); !slices.Equal(got, []string{"Later"}) {
		t.Errorf("tie %v", got)
	}
}

func TestAnExdateAndACancelledOverrideAreSkipped(t *testing.T) {
	found := mondays(func(s *EventSeries) {
		s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 9, 9))}
		cancelled := calHour(calWall(2026, 11, 23, 9), "", "")
		cancelled.Status = StatusCancelled
		s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 11, 23, 9)), Details: cancelled}}
	})
	if d := days(found); !slices.Equal(d, []int{2, 16, 30}) {
		t.Fatalf("got %v", d)
	}
}

// fromTheNinth is the Monday 09:00 standup from the 9th on moved to 10:00, half an hour, with new
// details.
func fromTheNinth(title string, hour, day int) EventOverride {
	moved := calDetails(stockholmAt(calWall(2026, 11, day, hour)), stockholmAt(calWall(2026, 11, day, hour, 30)), title)
	moved.Place = "Room 2"
	moved.Notes = "Agenda"
	moved.Reminder = ptr(5)
	moved.Attendees = []Attendee{{Email: "a@example.org"}}
	moved.Status = StatusTentative
	return EventOverride{RecurrenceID: stockholmAt(calWall(2026, 11, day, 9)), Details: moved, ThisAndFuture: true}
}

func TestThisAndFutureMovesEveryLaterOccurrence(t *testing.T) {
	found := mondays(func(s *EventSeries) { s.Overrides = []EventOverride{fromTheNinth("Moved", 10, 9)} })
	if d := days(found); !slices.Equal(d, []int{2, 9, 16, 23, 30}) {
		t.Fatalf("days %v", d)
	}
	if h := hours(found); !slices.Equal(h, []int{9, 10, 10, 10, 10}) {
		t.Errorf("hours %v", h)
	}
	var lengths []time.Duration
	for _, o := range found {
		lengths = append(lengths, o.End.Sub(o.Start))
	}
	if !slices.Equal(lengths, []time.Duration{time.Hour, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}) {
		t.Errorf("lengths %v", lengths)
	}
	if ti := titles(found); !slices.Equal(ti, []string{"Standup", "Moved", "Moved", "Moved", "Moved"}) {
		t.Errorf("titles %v", ti)
	}
	for _, o := range found[1:] {
		d := o.Details
		if d.Place != "Room 2" || d.Notes != "Agenda" || d.Reminder == nil || *d.Reminder != 5 || d.Status != StatusTentative ||
			len(d.Attendees) != 1 || d.Attendees[0].Email != "a@example.org" {
			t.Errorf("details %+v", d)
		}
	}
	for i, day := range []int{2, 9, 16, 23, 30} {
		if found[i].RecurrenceID == nil || *found[i].RecurrenceID != stockholmAt(calWall(2026, 11, day, 9)) {
			t.Errorf("recurrence id %d: %+v", i, found[i].RecurrenceID)
		}
	}
}

func TestAPlainOverrideInsideARangeWinsForItsOccurrence(t *testing.T) {
	found := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{
			fromTheNinth("Moved", 10, 9),
			{RecurrenceID: stockholmAt(calWall(2026, 11, 23, 9)), Details: calHour(calWall(2026, 11, 23, 13), "", "Single")},
		}
	})
	if h := hours(found); !slices.Equal(h, []int{9, 10, 10, 13, 10}) {
		t.Errorf("hours %v", h)
	}
	if ti := titles(found); !slices.Equal(ti, []string{"Standup", "Moved", "Moved", "Single", "Moved"}) {
		t.Errorf("titles %v", ti)
	}
}

func TestTwoRangesMakeTwoSegments(t *testing.T) {
	found := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{fromTheNinth("B", 11, 23), fromTheNinth("A", 10, 9)}
	})
	if h := hours(found); !slices.Equal(h, []int{9, 10, 10, 11, 11}) {
		t.Errorf("hours %v", h)
	}
	if ti := titles(found); !slices.Equal(ti, []string{"Standup", "A", "A", "B", "B"}) {
		t.Errorf("titles %v", ti)
	}
}

func TestAnExdateInsideARangeIsRemoved(t *testing.T) {
	found := mondays(func(s *EventSeries) {
		s.Overrides = []EventOverride{fromTheNinth("Moved", 10, 9)}
		s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 23, 9))}
	})
	if d := days(found); !slices.Equal(d, []int{2, 9, 16, 30}) {
		t.Fatalf("days %v", d)
	}
}

func TestACancelledRangeRemovesEveryLaterOccurrence(t *testing.T) {
	found := mondays(func(s *EventSeries) {
		cancelled := fromTheNinth("Moved", 10, 9)
		cancelled.Details.Status = StatusCancelled
		s.Overrides = []EventOverride{cancelled}
	})
	if d := days(found); !slices.Equal(d, []int{2}) {
		t.Fatalf("days %v", d)
	}
}

func TestARangeShiftsInWallTimeAcrossDST(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 3, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO;COUNT=8")
	s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 3, 16, 9)), Details: calHour(calWall(2026, 3, 16, 10), "", ""), ThisAndFuture: true}}
	found := expandIn(s, calInstant(2026, 3, 1), calInstant(2026, 5, 1))
	if h := hours(found); !slices.Equal(h, []int{9, 9, 10, 10, 10, 10, 10, 10}) {
		t.Errorf("hours %v", h)
	}
	for _, o := range found {
		if o.End.Sub(o.Start) != time.Hour {
			t.Errorf("length %v", o.End.Sub(o.Start))
		}
	}
}

func TestARangeMovesOccurrencesIntoTheWindowFromOutsideIt(t *testing.T) {
	// From the 2nd on, every Monday moves ten days later, to a Thursday.
	s := calSeries(ptr(calHour(calWall(2026, 11, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO")
	s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 11, 2, 9)), Details: calHour(calWall(2026, 11, 12, 9), "", ""), ThisAndFuture: true}}
	if d := days(expandIn(s, calInstant(2026, 12, 1), calInstant(2026, 12, 8))); !slices.Equal(d, []int{3}) {
		t.Fatalf("days %v", d)
	}
}

func TestASplitRangeCarriesOnFromTheNextFreeOccurrence(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 11, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO;COUNT=5")
	s.Overrides = []EventOverride{fromTheNinth("Moved", 10, 9),
		{RecurrenceID: stockholmAt(calWall(2026, 11, 23, 9)), Details: calHour(calWall(2026, 11, 23, 13), "", "Single")}}
	s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 16, 9))}
	ninth := stockholmAt(calWall(2026, 11, 9, 9))
	carried, ok := RangeAfter(ninth, s, calStockholm)
	if !ok || carried.RecurrenceID != stockholmAt(calWall(2026, 11, 30, 9)) ||
		carried.Details.Start != stockholmAt(calWall(2026, 11, 30, 10)) ||
		carried.Details.End != stockholmAt(calWall(2026, 11, 30, 10, 30)) ||
		carried.Details.Title != "Moved" || !carried.ThisAndFuture {
		t.Fatalf("carried %v %+v", ok, carried)
	}
	// No range starts at a plain override; none carries on past the last occurrence.
	if _, ok := RangeAfter(stockholmAt(calWall(2026, 11, 23, 9)), s, calStockholm); ok {
		t.Error("a plain override carried a range on")
	}
	s.ExDates = append(s.ExDates, stockholmAt(calWall(2026, 11, 30, 9)))
	if _, ok := RangeAfter(ninth, s, calStockholm); ok {
		t.Error("a range carried on past the last occurrence")
	}
}

func TestASplitRangeStopsAtTheNextRange(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 11, 2, 9), "", "")), "FREQ=WEEKLY;BYDAY=MO")
	s.Overrides = []EventOverride{fromTheNinth("A", 10, 9), fromTheNinth("B", 11, 16)}
	ninth := stockholmAt(calWall(2026, 11, 9, 9))
	if _, ok := RangeAfter(ninth, s, calStockholm); ok {
		t.Error("the 9th's range carried on into the 16th's")
	}
	s.Overrides = []EventOverride{fromTheNinth("A", 10, 9), fromTheNinth("B", 11, 23)}
	carried, ok := RangeAfter(ninth, s, calStockholm)
	if !ok || carried.RecurrenceID != stockholmAt(calWall(2026, 11, 16, 9)) {
		t.Fatalf("carried %v %+v", ok, carried)
	}
}

func TestARangeShiftedPastTheLastYearCarriesNothingOn(t *testing.T) {
	floating := func(day int) EventTime { return Floating(calWall(9999, 12, day, 9)) }
	base := calDetails(floating(2), Floating(calWall(9999, 12, 2, 10)), "Standup")
	rng := calDetails(floating(26), Floating(calWall(9999, 12, 26, 10)), "Late")
	s := calSeries(&base, "FREQ=WEEKLY")
	s.Overrides = []EventOverride{{RecurrenceID: floating(16), Details: rng, ThisAndFuture: true}}
	// The 23rd shifted by the range's ten days would fall in year 10000.
	if _, ok := RangeAfter(floating(16), s, calStockholm); ok {
		t.Error("a range carried on past year 9999")
	}
	if d := days(expandIn(s, calInstant(9999, 12, 1), calInstant(9999, 12, 31))); !slices.Equal(d, []int{2, 9, 26}) {
		t.Errorf("days %v", d)
	}
}

func TestASavedOverrideWithoutOrWithAnUnreadableRangeIsItsOwnOccurrenceOnly(t *testing.T) {
	ranged := fromTheNinth("Moved", 10, 9)
	data, err := json.Marshal(ranged)
	if err != nil {
		t.Fatal(err)
	}
	var back EventOverride
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, ranged) {
		t.Fatalf("round trip %v: %+v", err, back)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	delete(object, "thisAndFuture")
	older, _ := json.Marshal(object)
	var read EventOverride
	if err := json.Unmarshal(older, &read); err != nil || read.ThisAndFuture {
		t.Errorf("older %v %v", err, read.ThisAndFuture)
	}
	object["thisAndFuture"] = "yes"
	hostile, _ := json.Marshal(object)
	read = EventOverride{}
	if err := json.Unmarshal(hostile, &read); err != nil || read.ThisAndFuture {
		t.Errorf("hostile %v %v", err, read.ThisAndFuture)
	}
}

func TestAnRdateAddsAnOccurrence(t *testing.T) {
	found := mondays(func(s *EventSeries) { s.RDates = []EventTime{stockholmAt(calWall(2026, 11, 4, 9))} })
	if d := days(found); !slices.Equal(d, []int{2, 4, 9, 16, 23, 30}) {
		t.Errorf("days %v", d)
	}
	for _, o := range found {
		if o.End.Sub(o.Start) != time.Hour {
			t.Errorf("length %v", o.End.Sub(o.Start))
		}
	}
}

func TestARuleThatNeverMatchesStops(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 1, 1, 9), "", "")), "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30")
	if found := expandIn(s, calInstant(2026, 2, 1), calInstant(2126, 1, 1)); len(found) != 0 {
		t.Fatalf("got %d", len(found))
	}
}

func TestHostileRulesStayWithinCaps(t *testing.T) {
	hourly := calSeries(ptr(calHour(calWall(2026, 1, 1, 9), "", "")), "FREQ=HOURLY")
	many := expandIn(hourly, calInstant(2026, 1, 1), calInstant(2029, 1, 1))
	if len(many) > OccurrenceCap || len(many) == 0 {
		t.Errorf("hourly %d", len(many))
	}
	counted := calSeries(ptr(calHour(calWall(2026, 1, 1, 9), "", "")), "FREQ=DAILY;COUNT=1000000")
	if n := len(expandIn(counted, calInstant(2026, 1, 1), calInstant(2100, 1, 1))); n > OccurrenceCap {
		t.Errorf("counted %d", n)
	}
}

// steps is the work f took, by loop.
func steps(t *testing.T, f func()) map[string]int {
	t.Helper()
	counts := map[string]int{}
	countWork = func(loop string, n int) { counts[loop] += n }
	t.Cleanup(func() { countWork = nil })
	f()
	countWork = nil
	return counts
}

// stepMargin is how much more than one pass over its input a loop may take.
const stepMargin = 1.5

// atMostOnePass checks that a loop took no more than one pass's work, within the margin, and
// took some.
func atMostOnePass(t *testing.T, counts map[string]int, loop string, linear int) {
	t.Helper()
	if n := counts[loop]; n == 0 || float64(n) > stepMargin*float64(linear) {
		t.Errorf("%s took %d steps, one pass is %d", loop, n, linear)
	}
}

// TestAnEndlessMinutelyRuleIsBounded: a rule that recurs every minute (refused as MINUTELY, so
// made of HOURLY with every minute and second), or a million RDATEs, expands a month to at most
// the cap, in the work of the occurrences it keeps.
func TestAnEndlessMinutelyRuleIsBounded(t *testing.T) {
	if _, ok := ParseRule("FREQ=MINUTELY"); ok {
		t.Error("MINUTELY was read")
	}
	// A rule made in code with a frequency the reader refuses lays out its start only.
	base := calHour(calWall(2026, 11, 2, 9), "", "")
	minutely := EventSeries{UID: "m@example.org", Base: &base, Rule: &RecurrenceRule{Freq: "MINUTELY"}}
	if n := len(expandIn(minutely, november.from, november.to)); n != 1 {
		t.Errorf("a MINUTELY rule gave %d", n)
	}
	minutes := make([]string, 60)
	for i := range minutes {
		minutes[i] = strconv.Itoa(i)
	}
	every := "FREQ=HOURLY;BYMINUTE=" + strings.Join(minutes, ",") + ";BYSECOND=" + strings.Join(minutes, ",")
	s := calSeries(&base, every)
	if s.Rule == nil {
		t.Fatal("the every-second rule did not parse")
	}
	var found []Occurrence
	counts := steps(t, func() { found = expandIn(s, november.from, november.to) })
	if len(found) == 0 || len(found) > OccurrenceCap {
		t.Errorf("every second gave %d", len(found))
	}
	// One pass is the hours it takes to fill the cap, each costing itself, its day and its 3,600
	// candidates.
	hours := (OccurrenceCap + 3_599) / 3_600
	atMostOnePass(t, counts, "expand", hours*(1+1+3_600))
	million := EventSeries{UID: "r@example.org", Base: &base}
	million.RDates = make([]EventTime, 1_000_000)
	for i := range million.RDates {
		million.RDates[i] = UTCTime(calInstant(2026, 11, 2).Add(time.Duration(i) * time.Second))
	}
	var n int
	counts = steps(t, func() { n = len(expandIn(million, november.from, november.to)) })
	if n == 0 || n > OccurrenceCap {
		t.Errorf("a million RDATEs gave %d", n)
	}
	// One pass looks at the RDATEs until the cap is full.
	atMostOnePass(t, counts, "rdate", OccurrenceCap)
}

func TestOnlyTheWindowIsExpanded(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2020, 1, 1, 9), "", "")), "FREQ=DAILY")
	from := calInstant(2026, 11, 1)
	found := expandIn(s, from, calInstant(2026, 11, 8))
	if len(found) != 7 || found[0].Start.Before(from) {
		t.Fatalf("got %d", len(found))
	}
}

func TestAFloatingEventFollowsThePhoneZone(t *testing.T) {
	d := calDetails(Floating(calWall(2026, 3, 2, 9)), Floating(calWall(2026, 3, 2, 10)), "Standup")
	s := calSeries(&d, "FREQ=WEEKLY;BYDAY=MO;COUNT=12")
	found := Occurrences(s, calInstantIn(calNewYork, 2026, 3, 1), calInstantIn(calNewYork, 2026, 7, 1), calNewYork)
	if len(found) != 12 {
		t.Fatalf("got %d", len(found))
	}
	for _, o := range found {
		if calLocal(o.Start, calNewYork).Hour != 9 {
			t.Errorf("hour of %v", o.Start)
		}
	}
}

func TestADSTGapMovesForwardAndAnOverlapTakesTheFirst(t *testing.T) {
	spring := expandIn(calSeries(ptr(calHour(calWall(2026, 3, 29, 2, 30), "", "")), ""), calInstant(2026, 3, 1), calInstant(2026, 4, 1))
	if !sameInstants(starts(spring), []time.Time{calInstantIn(time.UTC, 2026, 3, 29, 1, 30)}) {
		t.Errorf("spring %v", starts(spring))
	}
	autumn := expandIn(calSeries(ptr(calHour(calWall(2026, 10, 25, 2, 30), "", "")), ""), calInstant(2026, 10, 1), calInstant(2026, 11, 1))
	if !sameInstants(starts(autumn), []time.Time{calInstantIn(time.UTC, 2026, 10, 25, 0, 30)}) {
		t.Errorf("autumn %v", starts(autumn))
	}
}

// A range set ten years before the window, in a zone only its VTIMEZONE defines, still moves the
// window's instances by its own shift: an hour later, from 10:00 to 11:00.
func TestARangeYearsBeforeTheWindowInAnOwnZoneShiftsTheWindow(t *testing.T) {
	own := "Made-up North"
	rng := calHour(calWall(2016, 7, 6, 11), own, "Later")
	s := calSeries(ptr(calHour(calWall(2016, 6, 1, 10), "", "")), "FREQ=WEEKLY")
	s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2016, 7, 6, 10)), Details: rng, ThisAndFuture: true}}
	s.Zones = map[string]ZoneRules{own: customZone()}
	found := expandIn(s, calInstant(2026, 7, 1), calInstant(2026, 8, 1))
	var want []time.Time
	for _, d := range []int{1, 8, 15, 22, 29} {
		want = append(want, calInstant(2026, 7, d, 11))
	}
	if !sameInstants(starts(found), want) {
		t.Errorf("starts %v", starts(found))
	}
	for _, o := range found {
		if o.Details.Title != "Later" {
			t.Errorf("title %q", o.Details.Title)
		}
	}
}

func TestBySecondSetsTheSecondsOfEachInstance(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 11, 2, 9), "", "")), "FREQ=DAILY;COUNT=5;BYSECOND=15,45")
	nine := calInstant(2026, 11, 2, 9)
	next := calInstant(2026, 11, 3, 9)
	want := []time.Time{nine, nine.Add(15 * time.Second), nine.Add(45 * time.Second), next.Add(15 * time.Second), next.Add(45 * time.Second)}
	if got := starts(expandIn(s, november.from, november.to)); !sameInstants(got, want) {
		t.Errorf("got %v", got)
	}
}

func locals(found []Occurrence) []CivilTime {
	var out []CivilTime
	for _, o := range found {
		out = append(out, calLocal(o.Start, calStockholm))
	}
	return out
}

func monthly31(parts string) []CivilTime {
	s := calSeries(ptr(calHour(calWall(2026, 1, 31, 9), "", "")), "FREQ=MONTHLY;COUNT=6"+parts)
	return locals(expandIn(s, calInstant(2026, 1, 1), calInstant(2027, 1, 1)))
}

func TestSkipMovesAnInvalidDateForwardOrBackward(t *testing.T) {
	if got, want := monthly31(";RSCALE=GREGORIAN;SKIP=FORWARD"), []CivilTime{calWall(2026, 1, 31, 9), calWall(2026, 3, 1, 9), calWall(2026, 3, 31, 9), calWall(2026, 5, 1, 9), calWall(2026, 5, 31, 9), calWall(2026, 7, 1, 9)}; !slices.Equal(got, want) {
		t.Errorf("forward %v", got)
	}
	if got, want := monthly31(";RSCALE=GREGORIAN;SKIP=BACKWARD"), []CivilTime{calWall(2026, 1, 31, 9), calWall(2026, 2, 28, 9), calWall(2026, 3, 31, 9), calWall(2026, 4, 30, 9), calWall(2026, 5, 31, 9), calWall(2026, 6, 30, 9)}; !slices.Equal(got, want) {
		t.Errorf("backward %v", got)
	}
	// OMIT, the default, leaves the short months out.
	omitted := []CivilTime{calWall(2026, 1, 31, 9), calWall(2026, 3, 31, 9), calWall(2026, 5, 31, 9), calWall(2026, 7, 31, 9), calWall(2026, 8, 31, 9), calWall(2026, 10, 31, 9)}
	if got := monthly31(";RSCALE=GREGORIAN;SKIP=OMIT"); !slices.Equal(got, omitted) {
		t.Errorf("omit %v", got)
	}
	if got := monthly31(""); !slices.Equal(got, omitted) {
		t.Errorf("default %v", got)
	}
}

// A day counted from the month's end that the month lacks (−31 in a 30-day month) lies before
// its first day: FORWARD gives the first, BACKWARD the previous month's last.
func TestSkipMovesANegativeDayTheMonthLacks(t *testing.T) {
	daysOf := func(skip string) []CivilTime {
		s := calSeries(ptr(calHour(calWall(2026, 1, 1, 9), "", "")), "FREQ=MONTHLY;COUNT=6;BYMONTHDAY=-31;RSCALE=GREGORIAN;SKIP="+skip)
		return locals(expandIn(s, calInstant(2026, 1, 1), calInstant(2027, 1, 1)))
	}
	firsts := func(months ...int) []CivilTime {
		var out []CivilTime
		for _, m := range months {
			out = append(out, calWall(2026, m, 1, 9))
		}
		return out
	}
	if got := daysOf("FORWARD"); !slices.Equal(got, firsts(1, 2, 3, 4, 5, 6)) {
		t.Errorf("forward %v", got)
	}
	if got, want := daysOf("BACKWARD"), []CivilTime{calWall(2026, 1, 1, 9), calWall(2026, 1, 31, 9), calWall(2026, 3, 1, 9), calWall(2026, 3, 31, 9), calWall(2026, 5, 1, 9), calWall(2026, 5, 31, 9)}; !slices.Equal(got, want) {
		t.Errorf("backward %v", got)
	}
	if got := daysOf("OMIT"); !slices.Equal(got, firsts(1, 3, 5, 7, 8, 10)) {
		t.Errorf("omit %v", got)
	}
}

func TestSkipMovesTheLeapDayOfAYearlySeries(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2028, 2, 29, 9), "", "")), "FREQ=YEARLY;COUNT=3;RSCALE=GREGORIAN;SKIP=FORWARD")
	got := locals(expandIn(s, calInstant(2028, 1, 1), calInstant(2032, 1, 1)))
	if want := []CivilTime{calWall(2028, 2, 29, 9), calWall(2029, 3, 1, 9), calWall(2030, 3, 1, 9)}; !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

// Another calendar's rule cannot be laid out in the Gregorian one: only its first occurrence shows.
func TestAnotherCalendarScaleShowsOnlyTheFirstOccurrence(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 2, 25, 9), "", "")), "FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=FORWARD")
	if got := starts(expandIn(s, calInstant(2026, 1, 1), calInstant(2036, 1, 1))); !sameInstants(got, []time.Time{calInstant(2026, 2, 25, 9)}) {
		t.Errorf("hebrew %v", got)
	}
	chinese := calSeries(ptr(calHour(calWall(2026, 2, 25, 9), "", "")), "FREQ=MONTHLY;RSCALE=CHINESE")
	if n := len(expandIn(chinese, calInstant(2026, 1, 1), calInstant(2027, 1, 1))); n != 1 {
		t.Errorf("chinese %d", n)
	}
}

// monthDays is each occurrence's month and day in Stockholm.
func monthDays(found []Occurrence) [][2]int {
	var out [][2]int
	for _, o := range found {
		l := calLocal(o.Start, calStockholm)
		out = append(out, [2]int{l.Month, l.Day})
	}
	return out
}

func TestBySetPosPicksFromEachPeriodsSet(t *testing.T) {
	cases := []struct {
		rule  string
		start int
		want  [][2]int
	}{
		{"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1", 30, [][2]int{{10, 30}, {11, 30}, {12, 31}}},
		{"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=1", 1, [][2]int{{10, 1}, {11, 2}, {12, 1}}},
		{"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-2", 29, [][2]int{{10, 29}, {11, 27}, {12, 30}}},
		{"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=2,-1", 2, [][2]int{{10, 2}, {10, 30}, {11, 3}, {11, 30}, {12, 2}, {12, 31}}},
	}
	for _, c := range cases {
		s := calSeries(ptr(calHour(calWall(2026, 10, c.start, 10), "", "")), c.rule)
		if got := monthDays(expandIn(s, calInstant(2026, 10, 1), calInstant(2027, 1, 1))); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v", c.rule, got)
		}
	}
}

// TestAnEventOfNoLengthAtTheWindowsEdges: an event of no length belongs to the window that
// starts at it, not to the one that ends at it.
func TestAnEventOfNoLengthAtTheWindowsEdges(t *testing.T) {
	at := calWall(2026, 11, 9, 9)
	instant := calDetails(stockholmAt(at), stockholmAt(at), "Reminder")
	moment := calInstant(2026, 11, 9, 9)
	if found := expandIn(calSeries(&instant, ""), moment, moment.Add(time.Hour)); len(found) != 1 {
		t.Errorf("starting at it: %d", len(found))
	}
	if found := expandIn(calSeries(&instant, ""), moment.Add(-time.Hour), moment); len(found) != 0 {
		t.Errorf("ending at it: %d", len(found))
	}
	if found := expandIn(calSeries(&instant, ""), moment.Add(-time.Hour), moment.Add(time.Second)); len(found) != 1 {
		t.Errorf("around it: %d", len(found))
	}
}
