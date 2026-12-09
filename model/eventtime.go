// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"time"
)

// TimeKind is which of the four kinds of time an EventTime is.
type TimeKind string

// The kinds of time.
const (
	// TimeDate is an all-day date: Wall's year, month and day.
	TimeDate TimeKind = "date"
	// TimeFloating is local wall time with no zone: it follows the phone.
	TimeFloating TimeKind = "floating"
	// TimeZoned is wall time in a zone (an IANA id, a Windows name, or a TZID the series'
	// VTIMEZONEs define).
	TimeZoned TimeKind = "zoned"
	// TimeUTC is an instant: UTC's seconds since 1970.
	TimeUTC TimeKind = "utc"
)

// EventTime is a DTSTART, DTEND, RECURRENCE-ID, RDATE or EXDATE value. It is comparable: two
// times are equal when they say the same thing.
type EventTime struct {
	Kind TimeKind  `json:"kind"`
	Wall CivilTime `json:"wall,omitzero"`
	Zone string    `json:"zone,omitempty"`
	UTC  int64     `json:"utc,omitempty"`
}

// DateOnly is an all-day date.
func DateOnly(year, month, day int) EventTime {
	return EventTime{Kind: TimeDate, Wall: CivilTime{Year: year, Month: month, Day: day}}
}

// Floating is a wall time that follows the phone's zone.
func Floating(wall CivilTime) EventTime { return EventTime{Kind: TimeFloating, Wall: wall} }

// Zoned is a wall time in a zone.
func Zoned(wall CivilTime, zone string) EventTime {
	return EventTime{Kind: TimeZoned, Wall: wall, Zone: zone}
}

// UTCTime is an instant, in whole seconds.
func UTCTime(at time.Time) EventTime { return EventTime{Kind: TimeUTC, UTC: at.Unix()} }

// IsDate reports an all-day date.
func (t EventTime) IsDate() bool { return t.Kind == TimeDate }

// UnmarshalJSON refuses a kind it does not know.
func (t *EventTime) UnmarshalJSON(b []byte) error {
	type plain EventTime
	var read plain
	if err := json.Unmarshal(b, &read); err != nil {
		return err
	}
	switch read.Kind {
	case TimeDate, TimeFloating, TimeZoned, TimeUTC:
	default:
		return fmt.Errorf("model: an event time of kind %q", read.Kind)
	}
	*t = EventTime(read)
	return nil
}

// Instant is the instant this time names on a phone in phone's zone; false when the time is not
// a valid date. zones are the calendar object's VTIMEZONEs by TZID: a zoned time whose zone
// neither the system nor the Windows table knows is read through them, and is phone-local
// without them.
func (t EventTime) Instant(phone *time.Location, zones map[string]ZoneRules) (time.Time, bool) {
	// A VTIMEZONE's onsets are expanded around the time's own year only (as Occurrences does).
	lo, hi := t.nearYears()
	book := newClockBook(phone, zones, lo, hi)
	wall, clock, ok := book.locate(t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(clock.instant(wall), 0).UTC(), true
}

// nearYears is the year of the time and those either side, within years 1...9999; all of them
// when it has none.
func (t EventTime) nearYears() (int, int) {
	year, ok := 0, false
	switch t.Kind {
	case TimeDate, TimeFloating, TimeZoned:
		year, ok = t.Wall.Year, true
	case TimeUTC:
		if w, valid := wallAt(t.UTC, 0); valid {
			year, ok = w.date().year, true
		}
	}
	if !ok || !validYear(year) {
		return minYear, maxYear
	}
	return max(year-1, minYear), min(year+1, maxYear)
}

// wallYear is the year of its wall clock (UTC's for a UTC time); enough to pick the years whose
// zone rules apply.
func (t EventTime) wallYear() (int, bool) {
	var w wallTime
	var ok bool
	switch t.Kind {
	case TimeDate:
		w, ok = newWall(t.Wall.Year, t.Wall.Month, t.Wall.Day, 0, 0, 0)
	case TimeFloating, TimeZoned:
		w, ok = wallOf(t.Wall)
	case TimeUTC:
		w, ok = wallAt(t.UTC, 0)
	}
	if !ok {
		return 0, false
	}
	return w.date().year, true
}

// moved is the same kind of time at another wall time of the same clock.
func (t EventTime) moved(to wallTime) EventTime {
	switch t.Kind {
	case TimeDate:
		d := to.date()
		return DateOnly(d.year, d.month, d.day)
	case TimeFloating:
		return Floating(to.civil())
	case TimeZoned:
		return Zoned(to.civil(), t.Zone)
	default:
		return EventTime{Kind: TimeUTC, UTC: int64(to)}
	}
}

// at is the same kind of time at another wall time of clock (the clock this time was located
// with); false outside the years a calendar date can have.
func (t EventTime) at(w wallTime, clock zoneClock) (EventTime, bool) {
	if !validYear(w.date().year) {
		return EventTime{}, false
	}
	switch t.Kind {
	case TimeDate:
		d := w.date()
		return DateOnly(d.year, d.month, d.day), true
	case TimeFloating:
		return Floating(w.civil()), true
	case TimeZoned:
		return Zoned(w.civil(), t.Zone), true
	default:
		return EventTime{Kind: TimeUTC, UTC: clock.instant(w)}, true
	}
}
