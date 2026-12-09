// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"strings"
	"testing"
	"time"
)

// A span is said in the zone given, with the weekday, and the year only when it is not this
// year's; a span over midnight names both days, and an all-day one no time.
func TestASpanIsSaidInLocalWords(t *testing.T) {
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 15, 0, 0, 0, stockholm)
	start := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	got := Span(start, start.Add(time.Hour), false, now, stockholm)
	for _, piece := range []string{"Fri", "27", "Nov", "12:00", "13:00"} {
		if !strings.Contains(got, piece) {
			t.Errorf("%q has no %q", got, piece)
		}
	}
	for _, piece := range []string{"2026", "11:00", "UTC", "T"} {
		if strings.Contains(got, piece) {
			t.Errorf("%q has %q", got, piece)
		}
	}
	nextYear := Span(start.AddDate(1, 0, 0), start.AddDate(1, 0, 0).Add(time.Hour), false, now, stockholm)
	if !strings.Contains(nextYear, "2027") {
		t.Errorf("%q has no year", nextYear)
	}
	night := Span(time.Date(2026, 11, 27, 22, 0, 0, 0, stockholm), time.Date(2026, 11, 28, 2, 0, 0, 0, stockholm), false, now, stockholm)
	if !strings.Contains(night, "27") || !strings.Contains(night, "28") {
		t.Errorf("%q does not name both days", night)
	}
	day := Span(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), true, now, stockholm)
	if strings.Contains(day, ":") || !strings.Contains(day, "27") {
		t.Errorf("all day: %q", day)
	}
	days := Span(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), true, now, stockholm)
	if !strings.Contains(days, "27") || !strings.Contains(days, "29") {
		t.Errorf("days: %q", days)
	}
}
