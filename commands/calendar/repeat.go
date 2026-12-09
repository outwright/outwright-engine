// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// A repeat as a person says it, with the editor's choices (RepeatPicker.swift and
// CustomRepeatView.swift): daily, every weekday, weekly (on some days), monthly (on the start's
// date, or on the weekday: its week of the month), yearly, every N days, weeks, months or years;
// then N times or until a day. An RRULE value is read as one; none ends a repeat.

const (
	// maxRepeat bounds a repeat's text.
	maxRepeat = 200
	// maxRepeatCount and maxInterval bound N times and every N, as the editor's counts.
	maxRepeatCount = 999
	maxInterval    = 999
)

// isoDays are the weekdays' English names, Monday first as ISO counts.
var isoDays = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

// repeatUnits are every N's units, singular and plural, to their frequency.
var repeatUnits = map[string]model.Frequency{"day": model.Daily, "days": model.Daily, "week": model.Weekly, "weeks": model.Weekly,
	"month": model.Monthly, "months": model.Monthly, "year": model.Yearly, "years": model.Yearly}

func repeatFailure(msg string) error {
	return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: msg, Param: "repeat"}
}

var errRepeatWords = repeatFailure("Say a repeat as daily, every weekday, weekly, weekly on tuesday, every 2 weeks, monthly, " +
	"monthly on the weekday, yearly or every 3 days, then 10 times or until 2027-06-30; none ends it; or give an RRULE.")

// readRepeat is the rule text gives for an event starting at start: nil and clear for none, nil
// for no text. zone is the clock a UTC start is read on (the event's or the daemon's); a zoned
// start is read in its own zone. Text that is no repeat is resolve_failed, naming repeat.
func readRepeat(text string, start model.EventTime, zone *time.Location) (rule *model.RecurrenceRule, clear bool, err error) {
	if len(text) > maxRepeat {
		return nil, false, repeatFailure("That repeat is too long.")
	}
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return nil, false, nil
	case strings.EqualFold(text, "none"):
		return nil, true, nil
	case strings.Contains(strings.ToUpper(text), "FREQ="):
		r, ok := model.ParseRule(text)
		if !ok {
			return nil, false, repeatFailure("That is not an RRULE's value.")
		}
		return &r, false, nil
	}
	// Commas, semicolons and then are how a person joins the parts: daily, then 10 times.
	words := slices.DeleteFunc(strings.Fields(strings.ToLower(strings.NewReplacer(",", " ", ";", " ").Replace(text))),
		func(w string) bool { return w == "then" })
	r, err := repeatWords(words, start, zone)
	if err != nil {
		return nil, false, err
	}
	return &r, false, nil
}

// repeatWords reads the words of a repeat: how often, on what, then how it ends.
func repeatWords(words []string, start model.EventTime, zone *time.Location) (model.RecurrenceRule, error) {
	day, ok := startDay(start, zone)
	if !ok || len(words) == 0 {
		return model.RecurrenceRule{}, errRepeatWords
	}
	r := model.RecurrenceRule{Interval: 1}
	switch w := words[0]; {
	case w == "daily":
		r.Freq, words = model.Daily, words[1:]
	case w == "weekly":
		r.Freq, words = model.Weekly, words[1:]
	case w == "monthly":
		r.Freq, words = model.Monthly, words[1:]
	case w == "yearly":
		r.Freq, words = model.Yearly, words[1:]
	case w == "every" && len(words) > 1 && words[1] == "weekday":
		r.Freq, words = model.Weekly, words[2:]
		for d := 1; d <= 5; d++ {
			r.ByDay = append(r.ByDay, model.WeekdayNum{Weekday: d})
		}
	case w == "every" && len(words) > 2:
		n, err := strconv.Atoi(words[1])
		freq, unit := repeatUnits[words[2]]
		if err != nil || !unit || n < 1 || n > maxInterval {
			return model.RecurrenceRule{}, errRepeatWords
		}
		r.Freq, r.Interval, words = freq, n, words[3:]
	default:
		return model.RecurrenceRule{}, errRepeatWords
	}
	if len(words) > 0 && words[0] == "on" {
		var err error
		if words, err = repeatOn(&r, words[1:], day); err != nil {
			return model.RecurrenceRule{}, err
		}
	}
	if r.Freq == model.Weekly && len(r.ByDay) == 0 {
		r.ByDay = []model.WeekdayNum{{Weekday: isoWeekday(day)}}
	}
	if err := repeatEnd(&r, words, start, day, zone); err != nil {
		return model.RecurrenceRule{}, err
	}
	return r, nil
}

// repeatOn reads what follows on: weekdays for a weekly repeat (none yet chosen), "the weekday"
// for a monthly one; the words after it are left.
func repeatOn(r *model.RecurrenceRule, words []string, day time.Time) ([]string, error) {
	switch {
	case r.Freq == model.Weekly && len(r.ByDay) == 0:
		for len(words) > 0 {
			d, ok := weekdayNamed(words[0])
			if !ok {
				break
			}
			if !slices.ContainsFunc(r.ByDay, func(w model.WeekdayNum) bool { return w.Weekday == d }) {
				r.ByDay = append(r.ByDay, model.WeekdayNum{Weekday: d})
			}
			words = words[1:]
		}
		if len(r.ByDay) == 0 {
			return nil, errRepeatWords
		}
		slices.SortFunc(r.ByDay, func(a, b model.WeekdayNum) int { return a.Weekday - b.Weekday })
		return words, nil
	case r.Freq == model.Monthly && len(words) >= 2 && words[0] == "the" && words[1] == "weekday":
		r.ByDay = []model.WeekdayNum{{Weekday: isoWeekday(day), Ordinal: weekOfMonth(day)}}
		return words[2:], nil
	}
	return nil, errRepeatWords
}

// repeatEnd reads how a repeat ends: nothing (never), N times, or until a day (the whole of it,
// as the editor writes UNTIL: a date for an all-day event, the day's last second as wall time for
// a floating one, else in UTC); a day before the start's is refused.
func repeatEnd(r *model.RecurrenceRule, words []string, start model.EventTime, day time.Time, zone *time.Location) error {
	switch {
	case len(words) == 0:
		return nil
	case len(words) == 2 && words[1] == "times":
		n, err := strconv.Atoi(words[0])
		if err != nil || n < 1 || n > maxRepeatCount {
			return repeatFailure("A repeat ends after 1 to 999 times.")
		}
		r.Count = &n
		return nil
	case len(words) == 2 && words[0] == "until":
		last, err := time.Parse(time.DateOnly, words[1])
		if err != nil || !validYear(last.Year()) {
			return repeatFailure("A repeat ends until a day written as 2027-06-30.")
		}
		if last.Before(time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)) {
			return repeatFailure("A repeat ends on or after the day it starts.")
		}
		until := untilOf(last, start, zone)
		r.Until = &until
		return nil
	}
	return errRepeatWords
}

// untilOf is the last moment of a day as an event's UNTIL.
func untilOf(last time.Time, start model.EventTime, zone *time.Location) model.EventTime {
	switch start.Kind {
	case model.TimeDate:
		return model.DateOnly(last.Year(), int(last.Month()), last.Day())
	case model.TimeFloating:
		return model.Floating(model.CivilTime{Year: last.Year(), Month: int(last.Month()), Day: last.Day(), Hour: 23, Minute: 59, Second: 59})
	}
	return model.UTCTime(time.Date(last.Year(), last.Month(), last.Day(), 23, 59, 59, 0, clockOf(start, zone)))
}

// clockOf is the zone a start is read on: its own when it has one, else zone.
func clockOf(start model.EventTime, zone *time.Location) *time.Location {
	if start.Kind == model.TimeZoned {
		if z, err := time.LoadLocation(start.Zone); err == nil {
			return z
		}
	}
	if zone == nil {
		return time.UTC
	}
	return zone
}

// startDay is the start's day on its clock, at midnight UTC; false for a start that is no day.
func startDay(start model.EventTime, zone *time.Location) (time.Time, bool) {
	if start.Kind == model.TimeUTC {
		at := time.Unix(start.UTC, 0).In(clockOf(start, zone))
		return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC), validYear(at.Year())
	}
	w := start.Wall
	day := time.Date(w.Year, time.Month(w.Month), w.Day, 0, 0, 0, 0, time.UTC)
	return day, validYear(w.Year) && day.Day() == w.Day
}

// isoWeekday is a day's weekday as ISO counts it: 1 for Monday to 7 for Sunday.
func isoWeekday(day time.Time) int {
	if day.Weekday() == time.Sunday {
		return 7
	}
	return int(day.Weekday())
}

// weekdayNamed is the ISO weekday a word names: its English name or its first three letters.
func weekdayNamed(word string) (int, bool) {
	for i, name := range isoDays {
		if word == name || word == name[:3] {
			return i + 1, true
		}
	}
	return 0, false
}

// firstOn is an event's start and end moved forward whole days, the clock kept, to the first day a
// weekly rule's days hold when the start is not one of them, as Outlook lays out such a series;
// any other rule leaves them.
func firstOn(rule model.RecurrenceRule, start, end model.EventTime, zone *time.Location) (model.EventTime, model.EventTime) {
	if rule.Freq != model.Weekly || len(rule.ByDay) == 0 || slices.ContainsFunc(rule.ByDay, func(w model.WeekdayNum) bool { return w.Ordinal != 0 }) {
		return start, end
	}
	day, ok := startDay(start, zone)
	if !ok {
		return start, end
	}
	for n := 0; n < 7; n++ {
		d := isoWeekday(day.AddDate(0, 0, n))
		if slices.ContainsFunc(rule.ByDay, func(w model.WeekdayNum) bool { return w.Weekday == d }) {
			return laterBy(start, n, zone), laterBy(end, n, zone)
		}
	}
	return start, end
}

// laterBy is a time n days later on its own clock.
func laterBy(t model.EventTime, n int, zone *time.Location) model.EventTime {
	if n == 0 {
		return t
	}
	if t.Kind == model.TimeUTC {
		return model.UTCTime(time.Unix(t.UTC, 0).In(clockOf(t, zone)).AddDate(0, 0, n))
	}
	w := t.Wall
	at := time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC).AddDate(0, 0, n)
	t.Wall = model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: w.Hour, Minute: w.Minute, Second: w.Second}
	return t
}

// followed is a series' rule after its start moved from old to start, as the editor keeps a
// repeat: a weekly repeat on the old start's weekday moves to the new one, a monthly or yearly one
// on the old start's date (or weekday of the month) to the new start's; and an UNTIL takes the
// new start's kind, kept at the end of the same day. phone is the clock old was read on, zone the
// one start is.
func followed(rule model.RecurrenceRule, old, start model.EventTime, phone, zone *time.Location) model.RecurrenceRule {
	out := rule
	was, ok := startDay(old, phone)
	now, ok2 := startDay(start, zone)
	if !ok || !ok2 {
		return out
	}
	if len(rule.ByDay) == 1 && rule.ByDay[0].Weekday == isoWeekday(was) {
		switch {
		case rule.Freq == model.Weekly && rule.ByDay[0].Ordinal == 0:
			out.ByDay = []model.WeekdayNum{{Weekday: isoWeekday(now)}}
		case rule.Freq == model.Monthly && rule.ByDay[0].Ordinal == weekOfMonth(was):
			out.ByDay = []model.WeekdayNum{{Weekday: isoWeekday(now), Ordinal: weekOfMonth(now)}}
		}
	}
	if slices.Equal(rule.ByMonthDay, []int{was.Day()}) {
		out.ByMonthDay = []int{now.Day()}
	}
	if rule.Freq == model.Yearly && slices.Equal(rule.ByMonth, []int{int(was.Month())}) {
		out.ByMonth = []int{int(now.Month())}
	}
	if rule.Until != nil && !sameClock(old, start) {
		if last, ok := untilDay(*rule.Until, old, phone); ok {
			until := untilOf(last, start, zone)
			out.Until = &until
		}
	}
	return out
}

// weekOfMonth is a day's week of its month as BYDAY counts it: 1 to 4, the fifth as the last (-1).
func weekOfMonth(day time.Time) int {
	if week := (day.Day()-1)/7 + 1; week < 5 {
		return week
	}
	return -1
}

// sameClock is whether two times are of one kind, zoned ones in one zone.
func sameClock(a, b model.EventTime) bool {
	return a.Kind == b.Kind && (a.Kind != model.TimeZoned || a.Zone == b.Zone)
}

// untilDay is the day an UNTIL ends, on the clock of the start it was written for.
func untilDay(until, start model.EventTime, phone *time.Location) (time.Time, bool) {
	if until.Kind == model.TimeUTC {
		at := time.Unix(until.UTC, 0).In(clockOf(start, phone))
		return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC), validYear(at.Year())
	}
	return startDay(until, phone)
}

// repeatText is a rule in the words readRepeat takes, for an event starting at start: words that
// make the same occurrences again. Empty for a rule the words cannot say (a day of the month, a
// month, a set position, another calendar scale).
func repeatText(r model.RecurrenceRule, start model.EventTime, zone *time.Location) string {
	day, ok := startDay(start, zone)
	if !ok || r.Interval < 1 || len(r.ByMonthDay)+len(r.ByMonth)+len(r.BySetPos)+len(r.ByYearDay)+len(r.ByWeekNo)+len(r.ByHour)+
		len(r.ByMinute)+len(r.BySecond)+len(r.OtherParts) > 0 || r.RScale != "" || r.Skip != "" {
		return ""
	}
	units := map[model.Frequency][2]string{model.Daily: {"daily", "days"}, model.Weekly: {"weekly", "weeks"},
		model.Monthly: {"monthly", "months"}, model.Yearly: {"yearly", "years"}}
	unit, known := units[r.Freq]
	if !known {
		return ""
	}
	often := unit[0]
	if r.Interval > 1 {
		often = fmt.Sprintf("every %d %s", r.Interval, unit[1])
	}
	weekdays := []model.WeekdayNum{{Weekday: 1}, {Weekday: 2}, {Weekday: 3}, {Weekday: 4}, {Weekday: 5}}
	switch {
	case len(r.ByDay) == 0 && r.Freq != model.Weekly:
	case r.Freq == model.Weekly && r.Interval == 1 && slices.Equal(r.ByDay, weekdays):
		often = "every weekday"
	case r.Freq == model.Weekly && len(r.ByDay) > 0:
		if r.Interval > 1 && r.WeekStart > 1 {
			// Which weeks count depends on where a week starts, which the words do not say.
			return ""
		}
		var days []string
		for _, d := range r.ByDay {
			if d.Ordinal != 0 || d.Weekday < 1 || d.Weekday > 7 {
				return ""
			}
			days = append(days, isoDays[d.Weekday-1])
		}
		often += " on " + strings.Join(days, ", ")
	case r.Freq == model.Monthly && len(r.ByDay) == 1 && r.ByDay[0] == model.WeekdayNum{Weekday: isoWeekday(day), Ordinal: weekOfMonth(day)}:
		often += " on the weekday"
	default:
		return ""
	}
	switch {
	case r.Count != nil:
		return fmt.Sprintf("%s, %d times", often, *r.Count)
	case r.Until != nil:
		last, ok := untilDay(*r.Until, start, zone)
		if !ok {
			return ""
		}
		return often + ", until " + last.Format(time.DateOnly)
	}
	return often
}
