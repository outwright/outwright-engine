// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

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

// monthDays is each occurrence's month and day in Stockholm.
func monthDays(found []Occurrence) [][2]int {
	var out [][2]int
	for _, o := range found {
		l := calLocal(o.Start, calStockholm)
		out = append(out, [2]int{l.Month, l.Day})
	}
	return out
}

func mustRule(t *testing.T, text string) RecurrenceRule {
	t.Helper()
	r, ok := ParseRule(text)
	if !ok {
		t.Fatalf("%q did not parse", text)
	}
	return r
}

// edited is a rule saved as JSON with some fields changed, read back.
func edited(t *testing.T, r RecurrenceRule, change map[string]any) RecurrenceRule {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	for k, v := range change {
		object[k] = v
	}
	data, err = json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	var back RecurrenceRule
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("decoding %s: %v", data, err)
	}
	return back
}

var realRules = []string{
	"FREQ=WEEKLY;BYDAY=MO,WE,FR;INTERVAL=2;UNTIL=20271231T235959Z",
	"FREQ=MONTHLY;BYDAY=-1FR;COUNT=12", "FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU",
	"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1", "FREQ=YEARLY;BYWEEKNO=20;BYDAY=MO;WKST=SU",
	"FREQ=DAILY;BYHOUR=9,12,17;BYMINUTE=0,30", "RRULE:FREQ=HOURLY;INTERVAL=3;BYYEARDAY=-1,100",
	"FREQ=MONTHLY;RSCALE=GREGORIAN;SKIP=FORWARD;BYMONTHDAY=31;BYSECOND=0,30",
	"FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=BACKWARD;X-OWN=Value",
}

var fuzzRuleParts = []string{
	"FREQ=", "YEARLY", "MONTHLY", "WEEKLY", "DAILY", "HOURLY", "MINUTELY", ";", ",", "=", "INTERVAL=", "COUNT=",
	"UNTIL=", "BYDAY=", "BYMONTHDAY=", "BYMONTH=", "BYSETPOS=", "BYYEARDAY=", "BYWEEKNO=", "BYHOUR=", "BYMINUTE=",
	"WKST=", "MO", "SU", "-1", "+2", "0", "53", "366", "99999999999", "20261231T235959Z", "T", "Z", "\x00", "é",
	"BYSECOND=", "60", "RSCALE=", "GREGORIAN", "HEBREW", "SKIP=", "OMIT", "BACKWARD", "FORWARD", "5L", "X-OWN=",
	"\r\n", "\"",
}

// checkRule holds what a parsed rule always is.
func checkRule(t *testing.T, text string) {
	r, ok := ParseRule(text)
	if !ok {
		return
	}
	if r.Interval < 1 || (r.Count != nil && *r.Count < 1) || len(r.OtherParts) > 16 {
		t.Errorf("%q: %+v", text, r)
	}
	for _, s := range r.BySecond {
		if s < 0 || s > 60 {
			t.Errorf("%q: second %d", text, s)
		}
	}
	for _, p := range r.OtherParts {
		if len(p) > 256 || strings.ContainsAny(p, ";") || strings.ContainsFunc(p, func(c rune) bool { return c < 32 || c == 127 }) {
			t.Errorf("%q: part %q", text, p)
		}
	}
	if back, ok := ParseRule(r.String()); !ok || back.String() != r.String() {
		t.Errorf("%q wrote %q, which reads as %q", text, r.String(), back.String())
	}
}

func randomScalar(rng *rand.Rand) rune {
	tricky := []rune{'\u00DF', '\u0149', '\uFB03', '\u01F0', '\u0390', '\u0301', '\u0308', '\u200D', '\uFEFF', '\u0130', '=', ';', ','}
	switch rng.IntN(4) {
	case 0:
		return tricky[rng.IntN(len(tricky))]
	case 1:
		return rune(32 + rng.IntN(95))
	default:
		r := rune(rng.IntN(0x110000))
		if !utf8.ValidRune(r) {
			return '�'
		}
		return r
	}
}

func randomRule(rng *rand.Rand) (RecurrenceRule, bool) {
	pick := func(lo, hi int, signed bool) string {
		var out []string
		for range 1 + rng.IntN(3) {
			v := lo + rng.IntN(hi-lo+1)
			if signed && rng.IntN(2) == 0 && lo > 0 {
				v = -v
			}
			out = append(out, strconv.Itoa(v))
		}
		return strings.Join(out, ",")
	}
	one := func(list ...string) string { return list[rng.IntN(len(list))] }
	parts := []string{"FREQ=" + one("YEARLY", "MONTHLY", "WEEKLY", "DAILY", "HOURLY")}
	optional := []func() string{
		func() string { return "INTERVAL=" + strconv.Itoa(1+rng.IntN(5)) },
		func() string { return "COUNT=" + strconv.Itoa(1+rng.IntN(9999)) },
		func() string { return "UNTIL=20" + strconv.Itoa(20+rng.IntN(16)) + "0615T120000Z" },
		func() string {
			var days []string
			for range 1 + rng.IntN(3) {
				ordinal := ""
				if rng.IntN(2) == 0 {
					if o := rng.IntN(11) - 5; o != 0 {
						ordinal = strconv.Itoa(o)
					}
				}
				days = append(days, ordinal+one("MO", "TU", "WE", "TH", "FR", "SA", "SU"))
			}
			return "BYDAY=" + strings.Join(days, ",")
		},
		func() string { return "BYMONTHDAY=" + pick(1, 31, true) },
		func() string { return "BYMONTH=" + pick(1, 12, false) },
		func() string { return "BYSETPOS=" + pick(1, 10, true) },
		func() string { return "BYYEARDAY=" + pick(1, 366, true) },
		func() string { return "BYWEEKNO=" + pick(1, 53, true) },
		func() string { return "BYHOUR=" + pick(0, 23, false) },
		func() string { return "BYMINUTE=" + pick(0, 59, false) },
		func() string { return "WKST=" + one("MO", "SU", "WE") },
		func() string { return "BYSECOND=" + pick(0, 60, false) },
		func() string { return "RSCALE=" + one("GREGORIAN", "GREGORIAN", "HEBREW", "CHINESE") },
		func() string { return "SKIP=" + one("OMIT", "BACKWARD", "FORWARD") },
		func() string { return "X-OWN=" + strconv.Itoa(rng.IntN(100)) },
	}
	for _, part := range optional {
		if rng.IntN(4) == 0 {
			parts = append(parts, part())
		}
	}
	return ParseRule(strings.Join(parts, ";"))
}

func randomStart(rng *rand.Rand) (EventTime, EventTime) {
	w := calWall(2018+rng.IntN(11), 1+rng.IntN(12), 1+rng.IntN(28), rng.IntN(24), rng.IntN(60))
	end := w
	end.Day += rng.IntN(2)
	switch rng.IntN(4) {
	case 0:
		return Floating(w), Floating(end)
	case 1:
		return DateOnly(w.Year, w.Month, w.Day), DateOnly(end.Year, end.Month, end.Day)
	case 2:
		return Zoned(w, "Custom Central"), Zoned(end, "Custom Central")
	default:
		return Zoned(w, "Pacific Standard Time"), Zoned(end, "Pacific Standard Time")
	}
}

// moved is a time days and minutes from another, of the same kind; a wall time is not
// normalised, so it may name no date.
func moved(at EventTime, days, minutes int) EventTime {
	switch at.Kind {
	case TimeUTC:
		at.UTC += int64(days*86400 + minutes*60)
	default:
		at.Wall.Day += days
		at.Wall.Minute += minutes
	}
	return at
}

// checkOccurrences holds what a layout always is.
func checkOccurrences(t *testing.T, s EventSeries, from, to time.Time) {
	found := Occurrences(s, from, to, calStockholm)
	if len(found) > OccurrenceCap {
		t.Errorf("%d occurrences", len(found))
	}
	for i, o := range found {
		if i > 0 && o.Start.Before(found[i-1].Start) {
			t.Errorf("out of order at %d", i)
		}
		if !o.Start.Before(to) || !(o.End.After(from) || !o.Start.Before(from)) {
			t.Errorf("%v–%v is outside %v–%v (%s)", o.Start, o.End, from, to, s.Rule)
		}
	}
}

// expandSeeds are FuzzExpand's seeds, run as unit cases by TestExpandSeeds.
func expandSeeds(_ testing.TB, add func(text string, startSeed int64, windowDays uint16, kind uint8)) {
	for i, r := range realRules {
		add(r, int64(i), uint16(30*(i+1)), uint8(i))
	}
	add("FREQ=HOURLY;BYMINUTE=0,15,30,45;BYSECOND=0,10,20,30,40,50", int64(5), uint16(800), uint8(2))
}

func checkExpand(t *testing.T, text string, startSeed int64, windowDays uint16, kind uint8) {
	checkRule(t, text)
	rule, ok := ParseRule(text)
	if !ok {
		return
	}
	rng := rand.New(rand.NewPCG(uint64(startSeed), uint64(kind)))
	start, end := randomStart(rng)
	base := calDetails(start, end, "Fuzz")
	s := EventSeries{UID: "fuzz@example.org", Base: &base, Rule: &rule, Zones: map[string]ZoneRules{"Custom Central": customZone()}}
	if kind%3 == 0 {
		s.Overrides = []EventOverride{{RecurrenceID: moved(start, int(kind), 0), Details: calDetails(moved(start, int(kind)+3, 30), moved(end, int(kind)+3, 30), "R"), ThisAndFuture: true}}
	}
	from := calInstant(2018+rng.IntN(13), 1+rng.IntN(12), 1)
	to := from.Add(time.Duration(1+int(windowDays)%2000) * 24 * time.Hour)
	checkOccurrences(t, s, from, to)
	checkInstancesAt(t, s, from, to)
}

// checkInstancesAt asks for the instances the series' layout over a window gives, and an instant
// that is none: each instance is one, or not known when the budget ran out before it.
func checkInstancesAt(t *testing.T, s EventSeries, from, to time.Time) {
	s.Overrides = nil
	ats := []time.Time{from.Add(time.Second)}
	for _, o := range Occurrences(s, from, to, time.UTC) {
		if len(ats) == 50 {
			break
		}
		ats = append(ats, o.Start)
	}
	is, known := InstancesAt(s, ats, time.UTC)
	if len(is) != len(ats) || len(known) != len(ats) {
		t.Fatalf("%d and %d answers for %d instants", len(is), len(known), len(ats))
	}
	for i := 1; i < len(ats); i++ {
		if !is[i] && known[i] {
			t.Errorf("the instance at %v is not one", ats[i])
		}
	}
}

// TestRecurrence is repeating events: the rule parsed and written back, series expanded with
// overrides and caps, and random rules kept within them.
func TestRecurrence(t *testing.T) {
	hour9 := func(y, m, d int) *EventDetails { return ptr(calHour(calWall(y, m, d, 9), "", "")) }
	scenario(t,
		step{"a rule is parsed and written back as words and in parts, and junk, hostile or saved-wrong rules are refused or clamped", func(t *testing.T) {
			r := mustRule(t, "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,-1FR;WKST=SU")
			if r.Freq != Weekly || r.Interval != 2 || r.WeekStart != 7 || !slices.Equal(r.ByDay, []WeekdayNum{{Weekday: 1}, {Weekday: 3}, {Weekday: 5, Ordinal: -1}}) {
				t.Errorf("weekly %+v", r)
			}
			if c := mustRule(t, "FREQ=DAILY;COUNT=5"); c.Count == nil || *c.Count != 5 || c.Until != nil {
				t.Errorf("count %+v", c)
			}
			if u := mustRule(t, "FREQ=DAILY;UNTIL=20261231T235959Z"); u.Until == nil || *u.Until != UTCTime(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)) {
				t.Errorf("until %+v", u.Until)
			}
			if u := mustRule(t, "FREQ=DAILY;UNTIL=20261231"); u.Until == nil || *u.Until != DateOnly(2026, 12, 31) {
				t.Errorf("until by date %+v", u.Until)
			}
			if mustRule(t, "FREQ=DAILY;INTERVAL=0").Interval != 1 {
				t.Error("interval zero")
			}
			for _, text := range []string{"", "garbage", "BYDAY=MO", "FREQ=MINUTELY", "FREQ=SECONDLY;COUNT=3", "FREQ=WEEKLY;INTERVAL=abc", "FREQ=WEEKLY;BYDAY=XX", "FREQ=MONTHLY;BYMONTHDAY=40",
				"FREQ=DAILY;UNTIL=2026-12-31", "FREQ=FORTNIGHTLY", "FREQ=DAILY;BYSECOND=61", "FREQ=DAILY;BYSECOND=-1", "FREQ=MONTHLY;RSCALE=GREGORIAN;SKIP=SIDEWAYS",
				"FREQ=YEARLY;RSCALE=;BYMONTH=2", "FREQ=YEARLY;RSCALE=GREGORIAN;BYMONTH=5L"} {
				if _, ok := ParseRule(text); ok {
					t.Errorf("%q parsed", text)
				}
			}
			x := mustRule(t, "FREQ=MONTHLY;RSCALE=gregorian;SKIP=BACKWARD;BYSECOND=0,30,60;X-OWN=Mixed-Case;BYHOUR=9;X-TWO=a,b")
			if !slices.Equal(x.BySecond, []int{0, 30, 60}) || x.RScale != "GREGORIAN" || x.Skip != SkipBackward || !slices.Equal(x.OtherParts, []string{"X-OWN=Mixed-Case", "X-TWO=a,b"}) || !slices.Equal(x.ByHour, []int{9}) {
				t.Errorf("parts %+v", x)
			}
			if h := mustRule(t, "FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=FORWARD"); h.RScale != "HEBREW" || len(h.ByMonth) != 0 || !slices.Equal(h.OtherParts, []string{"BYMONTH=5L"}) || h.Skip != SkipForward {
				t.Errorf("hebrew %+v", h)
			}
			if r := mustRule(t, "FREQ=DAILY;X-OWN=a\x07b;X-FINE=1"); !slices.Equal(r.OtherParts, []string{"X-FINE=1"}) {
				t.Errorf("unfit part kept %v", r.OtherParts)
			}
			if r := (RecurrenceRule{Freq: Daily, OtherParts: []string{"X-OWN=1", "x-own=1", "X-Two=a", "X-TWO=a", "X-TWO=A"}}).Clamped(); !slices.Equal(r.OtherParts, []string{"X-OWN=1", "X-TWO=a", "X-TWO=A"}) {
				t.Errorf("duplicate parts %v", r.OtherParts)
			}
			for _, text := range []string{"FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,-1FR;WKST=SU", "FREQ=DAILY;COUNT=5", "FREQ=DAILY;UNTIL=20261231T235959Z", "FREQ=DAILY;UNTIL=20261231",
				"FREQ=MONTHLY;RSCALE=GREGORIAN;BYMONTHDAY=31;BYSECOND=0,30;SKIP=FORWARD", "FREQ=YEARLY;RSCALE=HEBREW;BYMONTHDAY=8;SKIP=BACKWARD;BYMONTH=5L;X-OWN=Value"} {
				rule := mustRule(t, text)
				if rule.String() != text || !reflect.DeepEqual(mustRule(t, rule.String()), rule) {
					t.Errorf("%q wrote %q", text, rule.String())
				}
			}
			saved := edited(t, mustRule(t, "FREQ=MONTHLY;BYDAY=-1FR"), map[string]any{"interval": 0, "count": -5, "weekStart": 99, "byHour": []int{math.MaxInt, 9, -1},
				"byMinute": []int{math.MinInt, 30}, "byMonthDay": []int{0, 99, -1, math.MinInt}, "byMonth": []int{13, 6}, "bySetPos": []int{math.MinInt, 1}, "byYearDay": []int{math.MaxInt},
				"byWeekNo": []int{54, -53}, "bySecond": []int{math.MinInt, 61, 15, -1}, "rscale": "not a scale;", "skip": "FORWARD",
				"otherParts": []string{"X-OK=1", "FREQ=SECONDLY", "BYHOUR=3", "X-BAD=a\r\nb", "no-equals", "X-OK=1"},
				"byDay":      []map[string]int{{"weekday": 5, "ordinal": math.MinInt}, {"weekday": 99, "ordinal": 0}, {"weekday": 1, "ordinal": 2}}})
			if saved.Interval != 1 || saved.Count == nil || *saved.Count != 1 || saved.WeekStart != 1 || !slices.Equal(saved.ByHour, []int{9}) || !slices.Equal(saved.ByMinute, []int{30}) ||
				!slices.Equal(saved.ByMonthDay, []int{-1}) || !slices.Equal(saved.ByMonth, []int{6}) || !slices.Equal(saved.BySetPos, []int{1}) || len(saved.ByYearDay) != 0 ||
				!slices.Equal(saved.ByWeekNo, []int{-53}) || !slices.Equal(saved.BySecond, []int{15}) || saved.RScale != "" || saved.Skip != SkipForward ||
				!slices.Equal(saved.OtherParts, []string{"X-OK=1"}) || !slices.Equal(saved.ByDay, []WeekdayNum{{Weekday: 1, Ordinal: 2}}) {
				t.Errorf("a hostile saved rule: %+v", saved)
			}
			if huge := edited(t, mustRule(t, "FREQ=HOURLY"), map[string]any{"interval": math.MaxInt}); huge.Interval > 10_000 {
				t.Errorf("interval %d", huge.Interval)
			}
			var older RecurrenceRule
			if err := json.Unmarshal([]byte(`{"freq":"DAILY"}`), &older); err != nil || !reflect.DeepEqual(older, RecurrenceRule{Freq: Daily}.Clamped()) {
				t.Errorf("a rule saved with only its frequency: %v %+v", err, older)
			}
			if err := json.Unmarshal([]byte(`{"freq":"MINUTELY"}`), &older); err == nil {
				t.Error("a MINUTELY rule decoded")
			}
		}},
		step{"a series lays out its occurrences: weekly across DST, monthly, yearly, count, until, rdates, windows, floating time, gaps and skips", func(t *testing.T) {
			one := expandIn(calSeries(hour9(2026, 11, 9), ""), november.from, november.to)
			if len(one) != 1 || !one[0].Start.Equal(calInstant(2026, 11, 9, 9)) || !one[0].End.Equal(calInstant(2026, 11, 9, 10)) || one[0].AllDayStart != 0 {
				t.Errorf("a single event %+v", one)
			}
			christmas := calDetails(DateOnly(2026, 12, 24), DateOnly(2026, 12, 26), "Christmas")
			if f := expandIn(calSeries(&christmas, ""), calInstant(2026, 12, 1), calInstant(2027, 1, 1)); len(f) != 1 || f[0].AllDayStart != 20261224 || f[0].AllDayEnd != 20261226 || !f[0].End.Equal(calInstant(2026, 12, 26)) {
				t.Errorf("all day %+v", f)
			}
			weekly := expandIn(calSeries(hour9(2026, 3, 2), "FREQ=WEEKLY;BYDAY=MO;COUNT=12"), calInstant(2026, 3, 1), calInstant(2026, 7, 1))
			if len(weekly) != 12 {
				t.Fatalf("weekly %d", len(weekly))
			}
			for _, o := range weekly {
				want := 7
				if o.Start.Before(calInstant(2026, 3, 29, 3)) {
					want = 8
				}
				if calLocal(o.Start, calStockholm).Hour != 9 || o.Start.UTC().Hour() != want {
					t.Errorf("local time of %v", o.Start)
				}
			}
			fridays := days(expandIn(calSeries(ptr(calHour(calWall(2026, 1, 30, 10), "", "")), "FREQ=MONTHLY;BYDAY=-1FR"), calInstant(2026, 1, 1), calInstant(2027, 1, 1)))
			if !slices.Equal(fridays, []int{30, 27, 27, 24, 29, 26, 31, 28, 25, 30, 27, 25}) {
				t.Errorf("last fridays %v", fridays)
			}
			var years []int
			for _, o := range expandIn(calSeries(ptr(calHour(calWall(2026, 6, 1, 10), "", "")), "FREQ=YEARLY;BYMONTH=6;BYMONTHDAY=1"), calInstant(2026, 1, 1), calInstant(2029, 1, 1)) {
				years = append(years, calLocal(o.Start, calStockholm).Year)
			}
			if !slices.Equal(years, []int{2026, 2027, 2028}) {
				t.Errorf("years %v", years)
			}
			if n := len(expandIn(calSeries(hour9(2026, 11, 1), "FREQ=DAILY;COUNT=3"), november.from, november.to)); n != 3 {
				t.Errorf("count %d", n)
			}
			if d := days(expandIn(calSeries(hour9(2026, 11, 1), "FREQ=DAILY;UNTIL=20261105T235959Z"), november.from, november.to)); !slices.Equal(d, []int{1, 2, 3, 4, 5}) {
				t.Errorf("until %v", d)
			}
			withRDate := mondays(func(s *EventSeries) { s.RDates = []EventTime{stockholmAt(calWall(2026, 11, 4, 9))} })
			if d := days(withRDate); !slices.Equal(d, []int{2, 4, 9, 16, 23, 30}) || withRDate[1].End.Sub(withRDate[1].Start) != time.Hour {
				t.Errorf("rdate %v", d)
			}
			if f := expandIn(calSeries(ptr(calHour(calWall(2020, 1, 1, 9), "", "")), "FREQ=DAILY"), calInstant(2026, 11, 1), calInstant(2026, 11, 8)); len(f) != 7 || f[0].Start.Before(calInstant(2026, 11, 1)) {
				t.Errorf("only the window: %d", len(f))
			}
			if f := expandIn(calSeries(hour9(2026, 1, 1), "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30"), calInstant(2026, 2, 1), calInstant(2126, 1, 1)); len(f) != 0 {
				t.Errorf("a rule that never matches gave %d", len(f))
			}
			floating := calSeries(ptr(calDetails(Floating(calWall(2026, 3, 2, 9)), Floating(calWall(2026, 3, 2, 10)), "Standup")), "FREQ=WEEKLY;BYDAY=MO;COUNT=12")
			for _, o := range Occurrences(floating, calInstantIn(calNewYork, 2026, 3, 1), calInstantIn(calNewYork, 2026, 7, 1), calNewYork) {
				if calLocal(o.Start, calNewYork).Hour != 9 {
					t.Errorf("floating hour of %v", o.Start)
				}
			}
			for _, c := range []struct {
				at       CivilTime
				from, to time.Time
				want     time.Time
			}{
				{calWall(2026, 3, 29, 2, 30), calInstant(2026, 3, 1), calInstant(2026, 4, 1), calInstantIn(time.UTC, 2026, 3, 29, 1, 30)},
				{calWall(2026, 10, 25, 2, 30), calInstant(2026, 10, 1), calInstant(2026, 11, 1), calInstantIn(time.UTC, 2026, 10, 25, 0, 30)},
			} {
				if got := starts(expandIn(calSeries(ptr(calHour(c.at, "", "")), ""), c.from, c.to)); !sameInstants(got, []time.Time{c.want}) {
					t.Errorf("a gap or overlap at %+v: %v", c.at, got)
				}
			}
			nine, next := calInstant(2026, 11, 2, 9), calInstant(2026, 11, 3, 9)
			bySecond := starts(expandIn(calSeries(hour9(2026, 11, 2), "FREQ=DAILY;COUNT=5;BYSECOND=15,45"), november.from, november.to))
			if !sameInstants(bySecond, []time.Time{nine, nine.Add(15 * time.Second), nine.Add(45 * time.Second), next.Add(15 * time.Second), next.Add(45 * time.Second)}) {
				t.Errorf("by second %v", bySecond)
			}
			w := func(m, d int) CivilTime { return calWall(2026, m, d, 9) }
			omitted := []CivilTime{w(1, 31), w(3, 31), w(5, 31), w(7, 31), w(8, 31), w(10, 31)}
			for rule, want := range map[string][]CivilTime{
				";RSCALE=GREGORIAN;SKIP=FORWARD":  {w(1, 31), w(3, 1), w(3, 31), w(5, 1), w(5, 31), w(7, 1)},
				";RSCALE=GREGORIAN;SKIP=BACKWARD": {w(1, 31), w(2, 28), w(3, 31), w(4, 30), w(5, 31), w(6, 30)},
				";RSCALE=GREGORIAN;SKIP=OMIT":     omitted,
				"":                                omitted,
			} {
				if got := monthly31(rule); !slices.Equal(got, want) {
					t.Errorf("skip %q: %v", rule, got)
				}
			}
			firstOfEach := func(skip string) []CivilTime {
				s := calSeries(ptr(calHour(w(1, 1), "", "")), "FREQ=MONTHLY;COUNT=6;BYMONTHDAY=-31;RSCALE=GREGORIAN;SKIP="+skip)
				return locals(expandIn(s, calInstant(2026, 1, 1), calInstant(2027, 1, 1)))
			}
			if got := firstOfEach("FORWARD"); !slices.Equal(got, []CivilTime{w(1, 1), w(2, 1), w(3, 1), w(4, 1), w(5, 1), w(6, 1)}) {
				t.Errorf("-31 forward %v", got)
			}
			if got := firstOfEach("BACKWARD"); !slices.Equal(got, []CivilTime{w(1, 1), w(1, 31), w(3, 1), w(3, 31), w(5, 1), w(5, 31)}) {
				t.Errorf("-31 backward %v", got)
			}
			if got := firstOfEach("OMIT"); !slices.Equal(got, []CivilTime{w(1, 1), w(3, 1), w(5, 1), w(7, 1), w(8, 1), w(10, 1)}) {
				t.Errorf("-31 omit %v", got)
			}
			leap := calSeries(ptr(calHour(calWall(2028, 2, 29, 9), "", "")), "FREQ=YEARLY;COUNT=3;RSCALE=GREGORIAN;SKIP=FORWARD")
			if got := locals(expandIn(leap, calInstant(2028, 1, 1), calInstant(2032, 1, 1))); !slices.Equal(got, []CivilTime{calWall(2028, 2, 29, 9), calWall(2029, 3, 1, 9), calWall(2030, 3, 1, 9)}) {
				t.Errorf("leap day %v", got)
			}
			for _, rule := range []string{"FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=FORWARD", "FREQ=MONTHLY;RSCALE=CHINESE"} {
				other := calSeries(ptr(calHour(calWall(2026, 2, 25, 9), "", "")), rule)
				if got := len(expandIn(other, calInstant(2026, 1, 1), calInstant(2036, 1, 1))); got != 1 {
					t.Errorf("another calendar's rule %q laid out %d, only its first occurrence shows", rule, got)
				}
			}
			for _, c := range []struct {
				rule  string
				start int
				want  [][2]int
			}{
				{"BYSETPOS=-1", 30, [][2]int{{10, 30}, {11, 30}, {12, 31}}}, {"BYSETPOS=1", 1, [][2]int{{10, 1}, {11, 2}, {12, 1}}},
				{"BYSETPOS=-2", 29, [][2]int{{10, 29}, {11, 27}, {12, 30}}}, {"BYSETPOS=2,-1", 2, [][2]int{{10, 2}, {10, 30}, {11, 3}, {11, 30}, {12, 2}, {12, 31}}},
			} {
				s := calSeries(ptr(calHour(calWall(2026, 10, c.start, 10), "", "")), "FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;"+c.rule)
				if got := monthDays(expandIn(s, calInstant(2026, 10, 1), calInstant(2027, 1, 1))); !slices.Equal(got, c.want) {
					t.Errorf("%s: %v", c.rule, got)
				}
			}
			at := calWall(2026, 11, 9, 9)
			instant := calDetails(stockholmAt(at), stockholmAt(at), "Reminder")
			moment := calInstant(2026, 11, 9, 9)
			for name, c := range map[string]struct {
				from, to time.Time
				want     int
			}{"starting at it": {moment, moment.Add(time.Hour), 1}, "ending at it": {moment.Add(-time.Hour), moment, 0}, "around it": {moment.Add(-time.Hour), moment.Add(time.Second), 1}} {
				if n := len(expandIn(calSeries(&instant, ""), c.from, c.to)); n != c.want {
					t.Errorf("an event of no length, window %s: %d", name, n)
				}
			}
		}},
		step{"an override replaces, moves or cancels its occurrence, a range moves every later one, and a carried range is found or not", func(t *testing.T) {
			id := stockholmAt(calWall(2026, 11, 16, 9))
			on16 := func(found []Occurrence) (out []string) {
				for _, o := range found {
					if calLocal(o.Start, calStockholm).Day == 16 {
						out = append(out, fmt.Sprintf("%s@%d", o.Details.Title, calLocal(o.Start, calStockholm).Hour))
					}
				}
				return out
			}
			single := func(title string, seq int) EventOverride {
				d := calHour(calWall(2026, 11, 16, 13), "", title)
				d.Sequence = seq
				return EventOverride{RecurrenceID: id, Details: d}
			}
			if got := on16(mondays(func(s *EventSeries) { s.Overrides = []EventOverride{single("Moved", 0)} })); !slices.Equal(got, []string{"Moved@13"}) {
				t.Errorf("an override %v", got)
			}
			if got := on16(mondays(func(s *EventSeries) { s.Overrides = []EventOverride{single("New", 2), single("Old", 1)} })); !slices.Equal(got, []string{"New@13"}) {
				t.Errorf("highest sequence %v", got)
			}
			if got := on16(mondays(func(s *EventSeries) { s.Overrides = []EventOverride{single("First", 1), single("Later", 1)} })); !slices.Equal(got, []string{"Later@13"}) {
				t.Errorf("a tie %v", got)
			}
			cancelled := calHour(calWall(2026, 11, 23, 9), "", "")
			cancelled.Status = StatusCancelled
			skipped := mondays(func(s *EventSeries) {
				s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 9, 9))}
				s.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 11, 23, 9)), Details: cancelled}}
			})
			if d := days(skipped); !slices.Equal(d, []int{2, 16, 30}) {
				t.Errorf("exdate and cancelled override %v", d)
			}
			ranged := mondays(func(s *EventSeries) { s.Overrides = []EventOverride{fromTheNinth("Moved", 10, 9)} })
			if d, h := days(ranged), hours(ranged); !slices.Equal(d, []int{2, 9, 16, 23, 30}) || !slices.Equal(h, []int{9, 10, 10, 10, 10}) ||
				!slices.Equal(titles(ranged), []string{"Standup", "Moved", "Moved", "Moved", "Moved"}) {
				t.Errorf("a range: days %v hours %v titles %v", d, h, titles(ranged))
			}
			for i, o := range ranged {
				want := 30 * time.Minute
				if i == 0 {
					want = time.Hour
				}
				if o.End.Sub(o.Start) != want || o.RecurrenceID == nil || *o.RecurrenceID != stockholmAt(calWall(2026, 11, []int{2, 9, 16, 23, 30}[i], 9)) {
					t.Errorf("occurrence %d: %v %+v", i, o.End.Sub(o.Start), o.RecurrenceID)
				}
				if d := o.Details; i > 0 && (d.Place != "Room 2" || d.Notes != "Agenda" || d.Reminder == nil || *d.Reminder != 5 || d.Status != StatusTentative || len(d.Attendees) != 1) {
					t.Errorf("details of %d: %+v", i, d)
				}
			}
			mixed := mondays(func(s *EventSeries) {
				s.Overrides = []EventOverride{fromTheNinth("B", 11, 23), fromTheNinth("A", 10, 9), {RecurrenceID: stockholmAt(calWall(2026, 11, 16, 9)), Details: calHour(calWall(2026, 11, 16, 13), "", "Single")}}
				s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 30, 9))}
			})
			if h, ti := hours(mixed), titles(mixed); !slices.Equal(h, []int{9, 10, 13, 11}) || !slices.Equal(ti, []string{"Standup", "A", "Single", "B"}) {
				t.Errorf("two ranges, a plain override and an exdate: %v %v", h, ti)
			}
			gone := fromTheNinth("Moved", 10, 9)
			gone.Details.Status = StatusCancelled
			if d := days(mondays(func(s *EventSeries) { s.Overrides = []EventOverride{gone} })); !slices.Equal(d, []int{2}) {
				t.Errorf("a cancelled range %v", d)
			}
			dst := calSeries(hour9(2026, 3, 2), "FREQ=WEEKLY;BYDAY=MO;COUNT=8")
			dst.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 3, 16, 9)), Details: calHour(calWall(2026, 3, 16, 10), "", ""), ThisAndFuture: true}}
			if f := expandIn(dst, calInstant(2026, 3, 1), calInstant(2026, 5, 1)); !slices.Equal(hours(f), []int{9, 9, 10, 10, 10, 10, 10, 10}) || f[7].End.Sub(f[7].Start) != time.Hour {
				t.Errorf("a range across DST %v", hours(f))
			}
			far := calSeries(hour9(2026, 11, 2), "FREQ=WEEKLY;BYDAY=MO")
			far.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2026, 11, 2, 9)), Details: calHour(calWall(2026, 11, 12, 9), "", ""), ThisAndFuture: true}}
			if d := days(expandIn(far, calInstant(2026, 12, 1), calInstant(2026, 12, 8))); !slices.Equal(d, []int{3}) {
				t.Errorf("a range moves occurrences into the window from outside %v", d)
			}
			own := "Made-up North"
			tenYears := calSeries(hour9(2016, 6, 1), "FREQ=WEEKLY")
			tenYears.Overrides = []EventOverride{{RecurrenceID: stockholmAt(calWall(2016, 7, 6, 10)), Details: calHour(calWall(2016, 7, 6, 11), own, "Later"), ThisAndFuture: true}}
			tenYears.Zones = map[string]ZoneRules{own: customZone()}
			tenYears.Base = ptr(calHour(calWall(2016, 6, 1, 10), "", ""))
			var want []time.Time
			for _, d := range []int{1, 8, 15, 22, 29} {
				want = append(want, calInstant(2026, 7, d, 11))
			}
			if f := expandIn(tenYears, calInstant(2026, 7, 1), calInstant(2026, 8, 1)); !sameInstants(starts(f), want) || titles(f)[0] != "Later" {
				t.Errorf("a range set ten years before: %v", starts(f))
			}

			s := calSeries(hour9(2026, 11, 2), "FREQ=WEEKLY;BYDAY=MO;COUNT=5")
			s.Overrides = []EventOverride{fromTheNinth("Moved", 10, 9), {RecurrenceID: stockholmAt(calWall(2026, 11, 23, 9)), Details: calHour(calWall(2026, 11, 23, 13), "", "Single")}}
			s.ExDates = []EventTime{stockholmAt(calWall(2026, 11, 16, 9))}
			ninth := stockholmAt(calWall(2026, 11, 9, 9))
			carried, ok := RangeAfter(ninth, s, calStockholm)
			if !ok || carried.RecurrenceID != stockholmAt(calWall(2026, 11, 30, 9)) || carried.Details.Start != stockholmAt(calWall(2026, 11, 30, 10)) ||
				carried.Details.End != stockholmAt(calWall(2026, 11, 30, 10, 30)) || carried.Details.Title != "Moved" || !carried.ThisAndFuture {
				t.Errorf("carried %v %+v", ok, carried)
			}
			if _, ok := RangeAfter(stockholmAt(calWall(2026, 11, 23, 9)), s, calStockholm); ok {
				t.Error("a plain override carried a range on")
			}
			s.ExDates = append(s.ExDates, stockholmAt(calWall(2026, 11, 30, 9)))
			if _, ok := RangeAfter(ninth, s, calStockholm); ok {
				t.Error("a range carried on past the last occurrence")
			}
			two := calSeries(hour9(2026, 11, 2), "FREQ=WEEKLY;BYDAY=MO")
			two.Overrides = []EventOverride{fromTheNinth("A", 10, 9), fromTheNinth("B", 11, 16)}
			if _, ok := RangeAfter(ninth, two, calStockholm); ok {
				t.Error("the 9th's range carried on into the 16th's")
			}
			two.Overrides = []EventOverride{fromTheNinth("A", 10, 9), fromTheNinth("B", 11, 23)}
			if c, ok := RangeAfter(ninth, two, calStockholm); !ok || c.RecurrenceID != stockholmAt(calWall(2026, 11, 16, 9)) {
				t.Errorf("carried to the next free %v %+v", ok, c)
			}
			floating := func(day int) EventTime { return Floating(calWall(9999, 12, day, 9)) }
			late := calSeries(ptr(calDetails(floating(2), Floating(calWall(9999, 12, 2, 10)), "Standup")), "FREQ=WEEKLY")
			late.Overrides = []EventOverride{{RecurrenceID: floating(16), Details: calDetails(floating(26), Floating(calWall(9999, 12, 26, 10)), "Late"), ThisAndFuture: true}}
			if _, ok := RangeAfter(floating(16), late, calStockholm); ok {
				t.Error("a range carried on past year 9999")
			}
			if d := days(expandIn(late, calInstant(9999, 12, 1), calInstant(9999, 12, 31))); !slices.Equal(d, []int{2, 9, 26}) {
				t.Errorf("year 9999 %v", d)
			}
			data, err := json.Marshal(gone)
			var back EventOverride
			if err != nil || json.Unmarshal(data, &back) != nil || !reflect.DeepEqual(back, gone) {
				t.Fatalf("round trip %v %+v", err, back)
			}
			var object map[string]any
			_ = json.Unmarshal(data, &object)
			delete(object, "thisAndFuture")
			for name, mangled := range map[string]func(){"older": func() {}, "hostile": func() { object["thisAndFuture"] = "yes" }} {
				mangled()
				text, _ := json.Marshal(object)
				var read EventOverride
				if err := json.Unmarshal(text, &read); err != nil || read.ThisAndFuture {
					t.Errorf("%s save read %v %v", name, err, read.ThisAndFuture)
				}
			}
		}},
		step{"hostile rules stay within caps and the work of the occurrences they keep, and the checks hold over seeded random rules, overrides and strings", func(t *testing.T) {
			if _, ok := ParseRule("FREQ=MINUTELY"); ok {
				t.Error("MINUTELY was read")
			}
			base := calHour(calWall(2026, 11, 2, 9), "", "")
			minutely := EventSeries{UID: "m@example.org", Base: &base, Rule: &RecurrenceRule{Freq: "MINUTELY"}}
			if n := len(expandIn(minutely, november.from, november.to)); n != 1 {
				t.Errorf("a MINUTELY rule gave %d", n)
			}
			for _, rule := range []string{"FREQ=HOURLY", "FREQ=DAILY;COUNT=1000000"} {
				if n := len(expandIn(calSeries(&base, rule), calInstant(2026, 1, 1), calInstant(2100, 1, 1))); n == 0 || n > OccurrenceCap {
					t.Errorf("%s gave %d", rule, n)
				}
			}
			minutes := make([]string, 60)
			for i := range minutes {
				minutes[i] = strconv.Itoa(i)
			}
			every := calSeries(&base, "FREQ=HOURLY;BYMINUTE="+strings.Join(minutes, ",")+";BYSECOND="+strings.Join(minutes, ","))
			var found []Occurrence
			counts := steps(t, func() { found = expandIn(every, november.from, november.to) })
			if len(found) == 0 || len(found) > OccurrenceCap {
				t.Errorf("every second gave %d", len(found))
			}
			// One pass is the hours it takes to fill the cap, each costing itself, its day and its 3,600 candidates.
			atMostOnePass(t, counts, "expand", (OccurrenceCap+3_599)/3_600*(1+1+3_600))
			many := EventSeries{UID: "r@example.org", Base: &base, RDates: make([]EventTime, OccurrenceCap+500)}
			for i := range many.RDates {
				many.RDates[i] = UTCTime(calInstant(2026, 11, 2).Add(time.Duration(i) * time.Second))
			}
			var n int
			counts = steps(t, func() { n = len(expandIn(many, november.from, november.to)) })
			if n == 0 || n > OccurrenceCap {
				t.Errorf("RDATEs gave %d", n)
			}
			atMostOnePass(t, counts, "rdate", OccurrenceCap)

			// Own-zone and DST-gap series over forty years stay linear in what they lay out.
			own := calSeries(ptr(calHour(calWall(2026, 3, 29, 2, 30), "Custom Central", "")), "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=29;COUNT=40")
			own.Zones = map[string]ZoneRules{"Custom Central": customZone()}
			var years []Occurrence
			counts = steps(t, func() { years = expandIn(own, calInstant(2026, 1, 1), calInstant(2067, 1, 1)) })
			if len(years) != 40 {
				t.Errorf("forty years in an own zone gave %d", len(years))
			}
			atMostOnePass(t, counts, "expand", 40*(1+366)*3)

			rng := rand.New(rand.NewPCG(0x5EED0001, 0))
			for round := range 200 {
				var text string
				switch round % 4 {
				case 3:
					var b strings.Builder
					for range rng.IntN(60) {
						b.WriteRune(randomScalar(rng))
					}
					text = b.String()
				case 0:
					b := make([]byte, rng.IntN(120))
					for i := range b {
						b[i] = byte(rng.IntN(128))
					}
					text = string(b)
				case 1:
					var b strings.Builder
					for range rng.IntN(16) {
						b.WriteString(fuzzRuleParts[rng.IntN(len(fuzzRuleParts))])
					}
					text = b.String()
				default:
					b := []byte(realRules[rng.IntN(len(realRules))])
					for range 1 + rng.IntN(5) {
						b[rng.IntN(len(b))] = byte(32 + rng.IntN(95))
					}
					text = string(b)
				}
				checkRule(t, text)
			}
			zones := map[string]ZoneRules{"Custom Central": customZone()}
			for expanded := 0; expanded < 40; {
				rule, ok := randomRule(rng)
				if !ok {
					continue
				}
				expanded++
				start, end := randomStart(rng)
				var overrides []EventOverride
				for range rng.IntN(5) {
					id := moved(start, rng.IntN(431)-30, 0)
					var from, to EventTime
					if rng.IntN(2) == 0 {
						from, to = randomStart(rng)
					} else {
						from, to = moved(id, rng.IntN(40001)-20000, rng.IntN(1201)-600), moved(id, rng.IntN(11)-5, 0)
					}
					d := calDetails(from, to, "Moved")
					if rng.IntN(5) == 0 {
						d.Status = StatusCancelled
					}
					d.Sequence = rng.IntN(3)
					overrides = append(overrides, EventOverride{RecurrenceID: id, Details: d, ThisAndFuture: rng.IntN(2) == 0})
				}
				var exdates []EventTime
				for range rng.IntN(4) {
					exdates = append(exdates, moved(start, rng.IntN(201), 0))
				}
				details := calDetails(start, end, "Fuzz")
				plain := EventSeries{UID: "fuzz@example.org", Base: &details, Rule: &rule, Zones: zones}
				withOverrides := plain
				withOverrides.ExDates, withOverrides.Overrides = exdates, overrides
				from := calInstant(2018+rng.IntN(13), 1+rng.IntN(12), 1)
				to := from.Add(time.Duration(1+rng.IntN(800)) * 24 * time.Hour)
				checkOccurrences(t, plain, from, to)
				checkOccurrences(t, withOverrides, from, to)
				for _, o := range overrides {
					RangeHolding(o.RecurrenceID, withOverrides, calStockholm)
					OwnOverride(o.RecurrenceID, withOverrides, calStockholm)
					if carried, ok := RangeAfter(o.RecurrenceID, withOverrides, calStockholm); ok && !carried.ThisAndFuture {
						t.Error("a carried range is not a range")
					}
				}
			}
			expandSeeds(t, func(text string, startSeed int64, windowDays uint16, kind uint8) {
				checkExpand(t, text, startSeed, windowDays, kind)
			})
		}},
	)
}
