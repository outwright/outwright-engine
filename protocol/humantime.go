// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import "time"

// day is a day as a person reads it, Fri 27 Nov, with the year when it is not now's.
func day(t, now time.Time) string {
	if t.Year() != now.Year() {
		return t.Format("Mon 2 Jan 2006")
	}
	return t.Format("Mon 2 Jan")
}

// Moment is an instant as a person reads it in loc: Fri 27 Nov 12:00.
func Moment(t, now time.Time, loc *time.Location) string {
	t, now = t.In(loc), now.In(loc)
	return day(t, now) + " " + t.Format("15:04")
}

// Span is a start and end as a person reads them in loc: Fri 27 Nov 12:00–13:00, both days when
// it goes over midnight, and days alone for an all-day span (start and end the first and the last
// day, read as dates whatever their zone).
func Span(start, end time.Time, allDay bool, now time.Time, loc *time.Location) string {
	now = now.In(loc)
	if allDay {
		first := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc)
		last := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, loc)
		if !last.After(first) {
			return day(first, now)
		}
		return day(first, now) + " – " + day(last, now)
	}
	start, end = start.In(loc), end.In(loc)
	if start.Year() == end.Year() && start.YearDay() == end.YearDay() {
		return day(start, now) + " " + start.Format("15:04") + "–" + end.Format("15:04")
	}
	return Moment(start, now, loc) + " – " + Moment(end, now, loc)
}
