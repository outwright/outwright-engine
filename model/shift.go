// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "time"

// Shifted is t moved as a series' start moved from from to to: by the same wall time, written in
// to's kind (a date, a floating time, a time in to's zone, or UTC). False for a time that is no
// date, which a caller keeps as it was.
func Shifted(t, from, to EventTime) (EventTime, bool) {
	at, ok := wallClock(t)
	a, ok2 := wallClock(from)
	b, ok3 := wallClock(to)
	if !ok || !ok2 || !ok3 {
		return t, false
	}
	moved := at.Add(b.Sub(a))
	if !validYear(moved.Year()) {
		return t, false
	}
	wall := CivilTime{Year: moved.Year(), Month: int(moved.Month()), Day: moved.Day(), Hour: moved.Hour(), Minute: moved.Minute(), Second: moved.Second()}
	switch to.Kind {
	case TimeDate:
		return DateOnly(wall.Year, wall.Month, wall.Day), true
	case TimeFloating:
		return Floating(wall), true
	case TimeZoned:
		return Zoned(wall, to.Zone), true
	}
	return UTCTime(moved), true
}

// wallClock is the wall time a value names on UTC's clock: midnight for a date.
func wallClock(t EventTime) (time.Time, bool) {
	if t.Kind == TimeUTC {
		return time.Unix(t.UTC, 0).UTC(), true
	}
	w := t.Wall
	if t.Kind == TimeDate {
		w.Hour, w.Minute, w.Second = 0, 0, 0
	}
	at := time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC)
	return at, validYear(w.Year) && at.Day() == w.Day && at.Hour() == w.Hour
}
