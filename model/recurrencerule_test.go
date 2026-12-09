// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Reading and writing a rule: the engine reads every RRULE the apps show and writes every one they save.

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

func TestParsesWeeklyByDay(t *testing.T) {
	r := mustRule(t, "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,-1FR;WKST=SU")
	if r.Freq != Weekly || r.Interval != 2 || r.WeekStart != 7 {
		t.Errorf("got %+v", r)
	}
	if want := []WeekdayNum{{Weekday: 1}, {Weekday: 3}, {Weekday: 5, Ordinal: -1}}; !slices.Equal(r.ByDay, want) {
		t.Errorf("byDay %v", r.ByDay)
	}
}

func TestParsesUntilAndCount(t *testing.T) {
	counted := mustRule(t, "FREQ=DAILY;COUNT=5")
	if counted.Count == nil || *counted.Count != 5 || counted.Until != nil {
		t.Errorf("counted %+v", counted)
	}
	until := mustRule(t, "FREQ=DAILY;UNTIL=20261231T235959Z")
	if until.Until == nil || *until.Until != UTCTime(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)) {
		t.Errorf("until %+v", until.Until)
	}
	byDate := mustRule(t, "FREQ=DAILY;UNTIL=20261231")
	if byDate.Until == nil || *byDate.Until != DateOnly(2026, 12, 31) {
		t.Errorf("by date %+v", byDate.Until)
	}
}

func TestMinutelyIsRefused(t *testing.T) {
	for _, text := range []string{"FREQ=MINUTELY", "FREQ=SECONDLY;COUNT=3"} {
		if _, ok := ParseRule(text); ok {
			t.Errorf("%q parsed", text)
		}
	}
}

func TestIntervalZeroReadsAsOne(t *testing.T) {
	if r := mustRule(t, "FREQ=DAILY;INTERVAL=0"); r.Interval != 1 {
		t.Errorf("interval %d", r.Interval)
	}
}

// Saved rules are hostile: decoding goes through the same clamps as parsing.
func TestADecodedRuleIsClampedAndExpands(t *testing.T) {
	r := edited(t, mustRule(t, "FREQ=MONTHLY;BYDAY=-1FR"), map[string]any{
		"interval":   0,
		"count":      -5,
		"weekStart":  99,
		"byHour":     []int{math.MaxInt, 9, -1},
		"byMinute":   []int{math.MinInt, 30},
		"byMonthDay": []int{0, 99, -1, math.MinInt},
		"byMonth":    []int{13, 6},
		"bySetPos":   []int{math.MinInt, 1},
		"byYearDay":  []int{math.MaxInt},
		"byWeekNo":   []int{54, -53},
		"byDay": []map[string]int{{"weekday": 5, "ordinal": math.MinInt}, {"weekday": 99, "ordinal": 0},
			{"weekday": 1, "ordinal": 2}},
	})
	if r.Interval != 1 || r.Count == nil || *r.Count != 1 || r.WeekStart != 1 {
		t.Fatalf("got %+v", r)
	}
	checks := []struct {
		name      string
		got, want []int
	}{
		{"byHour", r.ByHour, []int{9}}, {"byMinute", r.ByMinute, []int{30}}, {"byMonthDay", r.ByMonthDay, []int{-1}},
		{"byMonth", r.ByMonth, []int{6}}, {"bySetPos", r.BySetPos, []int{1}}, {"byYearDay", r.ByYearDay, nil},
		{"byWeekNo", r.ByWeekNo, []int{-53}},
	}
	for _, c := range checks {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s %v", c.name, c.got)
		}
	}
	if !slices.Equal(r.ByDay, []WeekdayNum{{Weekday: 1, Ordinal: 2}}) {
		t.Fatalf("byDay %v", r.ByDay)
	}
	s := calSeries(ptr(calHour(calWall(2026, 1, 30, 10), "", "")), "")
	s.Rule = &r
	if n := len(expandIn(s, calInstant(2026, 1, 1), calInstant(2027, 1, 1))); n != 1 {
		t.Errorf("found %d", n)
	}
}

func TestAHugeIntervalDecodesWithoutTrapping(t *testing.T) {
	r := edited(t, mustRule(t, "FREQ=HOURLY"), map[string]any{"interval": math.MaxInt})
	if r.Interval > 10_000 {
		t.Fatalf("interval %d", r.Interval)
	}
	s := calSeries(ptr(calHour(calWall(2026, 1, 1, 9), "", "")), "")
	s.Rule = &r
	if n := len(expandIn(s, calInstant(2026, 1, 1), calInstant(2100, 1, 1))); n > OccurrenceCap {
		t.Errorf("found %d", n)
	}
}

func TestJunkIsNotARule(t *testing.T) {
	for _, text := range []string{"", "garbage", "BYDAY=MO", "FREQ=WEEKLY;INTERVAL=abc", "FREQ=WEEKLY;BYDAY=XX",
		"FREQ=MONTHLY;BYMONTHDAY=40", "FREQ=DAILY;UNTIL=2026-12-31", "FREQ=FORTNIGHTLY"} {
		if _, ok := ParseRule(text); ok {
			t.Errorf("%q parsed", text)
		}
	}
}

func TestSecondsScaleSkipAndUnknownPartsAreKept(t *testing.T) {
	r := mustRule(t, "FREQ=MONTHLY;RSCALE=gregorian;SKIP=BACKWARD;BYSECOND=0,30,60;X-OWN=Mixed-Case;BYHOUR=9;X-TWO=a,b")
	if !slices.Equal(r.BySecond, []int{0, 30, 60}) || r.RScale != "GREGORIAN" || r.Skip != SkipBackward ||
		!slices.Equal(r.OtherParts, []string{"X-OWN=Mixed-Case", "X-TWO=a,b"}) || !slices.Equal(r.ByHour, []int{9}) {
		t.Errorf("got %+v", r)
	}
	// A leap month of another calendar (RFC 7529) is kept as text.
	hebrew := mustRule(t, "FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=FORWARD")
	if hebrew.RScale != "HEBREW" || len(hebrew.ByMonth) != 0 || !slices.Equal(hebrew.OtherParts, []string{"BYMONTH=5L"}) ||
		!slices.Equal(hebrew.ByMonthDay, []int{8}) || hebrew.Skip != SkipForward {
		t.Errorf("hebrew %+v", hebrew)
	}
}

func TestMalformedSecondsScaleAndSkipAreNotARule(t *testing.T) {
	for _, text := range []string{"FREQ=DAILY;BYSECOND=61", "FREQ=DAILY;BYSECOND=-1", "FREQ=MONTHLY;RSCALE=GREGORIAN;SKIP=SIDEWAYS",
		"FREQ=YEARLY;RSCALE=;BYMONTH=2", "FREQ=YEARLY;RSCALE=GREGORIAN;BYMONTH=5L"} {
		if _, ok := ParseRule(text); ok {
			t.Errorf("%q parsed", text)
		}
	}
	// An unknown part unfit to write back is dropped, the rest of the rule kept.
	if r := mustRule(t, "FREQ=DAILY;X-OWN=a\x07b;X-FINE=1"); !slices.Equal(r.OtherParts, []string{"X-FINE=1"}) {
		t.Errorf("other parts %v", r.OtherParts)
	}
}

// Two other parts that differ only in the case of their name are one part.
func TestOtherPartsDifferingInNameCaseAreOne(t *testing.T) {
	r := RecurrenceRule{Freq: Daily, OtherParts: []string{"X-OWN=1", "x-own=1", "X-Two=a", "X-TWO=a", "X-TWO=A"}}.Clamped()
	if !slices.Equal(r.OtherParts, []string{"X-OWN=1", "X-TWO=a", "X-TWO=A"}) {
		t.Errorf("got %v", r.OtherParts)
	}
}

// Saved rules are hostile: the new parts go through the same checks as parsing.
func TestDecodedPartsAreChecked(t *testing.T) {
	r := edited(t, mustRule(t, "FREQ=DAILY"), map[string]any{
		"bySecond":   []int{math.MinInt, 61, 15, -1},
		"rscale":     "not a scale;",
		"skip":       "FORWARD",
		"otherParts": []string{"X-OK=1", "FREQ=SECONDLY", "BYHOUR=3", "X-BAD=a\r\nb", "no-equals", "X-OK=1"},
	})
	if !slices.Equal(r.BySecond, []int{15}) || r.RScale != "" || r.Skip != SkipForward || !slices.Equal(r.OtherParts, []string{"X-OK=1"}) {
		t.Errorf("got %+v", r)
	}
	// A rule saved with only its frequency still decodes.
	var old RecurrenceRule
	if err := json.Unmarshal([]byte(`{"freq":"DAILY"}`), &old); err != nil || !reflect.DeepEqual(old, RecurrenceRule{Freq: Daily}.Clamped()) {
		t.Errorf("old %v %+v", err, old)
	}
	// A frequency the reader refuses is refused when saved too.
	if err := json.Unmarshal([]byte(`{"freq":"MINUTELY"}`), &old); err == nil {
		t.Error("a MINUTELY rule decoded")
	}
}

// The text a rule is written as reads back as the same rule.
func TestARuleWritesAsItReads(t *testing.T) {
	for _, text := range []string{
		"FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,-1FR;WKST=SU",
		"FREQ=DAILY;COUNT=5",
		"FREQ=DAILY;UNTIL=20261231T235959Z",
		"FREQ=DAILY;UNTIL=20261231",
		"FREQ=MONTHLY;RSCALE=GREGORIAN;BYMONTHDAY=31;BYSECOND=0,30;SKIP=FORWARD",
		"FREQ=YEARLY;RSCALE=HEBREW;BYMONTHDAY=8;SKIP=BACKWARD;BYMONTH=5L;X-OWN=Value",
	} {
		r := mustRule(t, text)
		if got := r.String(); got != text {
			t.Errorf("%q wrote %q", text, got)
		}
		if back := mustRule(t, r.String()); !reflect.DeepEqual(back, r) {
			t.Errorf("%q read back as %+v", text, back)
		}
	}
}
