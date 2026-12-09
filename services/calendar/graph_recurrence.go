// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Between Graph's patternedRecurrence and an RRULE, as [MS-OXICAL] maps Exchange's patterns:
// daily, weekly, absolute and relative monthly and yearly, with an end date, a count or no end
// (GraphRecurrence.swift).

var graphWeekdays = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

var graphIndexes = map[string]int{"first": 1, "second": 2, "third": 3, "fourth": 4, "last": -1}

// graphWeekday is the ISO weekday a Graph day name is; false for none.
func graphWeekday(v any) (int, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	for i, name := range graphWeekdays {
		if strings.EqualFold(s, name) {
			return i + 1, true
		}
	}
	return 0, false
}

// graphRule is the rule a recurrence says; false when its pattern or range cannot be read.
func graphRule(recurrence map[string]any) (*model.RecurrenceRule, bool) {
	pattern, ok1 := recurrence["pattern"].(map[string]any)
	rng, ok2 := recurrence["range"].(map[string]any)
	if !ok1 || !ok2 {
		return nil, false
	}
	rule, ok := graphPatternRule(pattern)
	if !ok {
		return nil, false
	}
	switch rng["type"] {
	case "endDate":
		end, ok := graphDate(rng["endDate"])
		if !ok {
			return nil, false
		}
		rule.Until = &end
	case "numbered":
		n, ok := graphInt(rng["numberOfOccurrences"])
		if !ok || n <= 0 {
			return nil, false
		}
		rule.Count = &n
	case "noEnd":
	default:
		return nil, false
	}
	return &rule, true
}

// graphPatternRule is the rule of a pattern, without its range.
func graphPatternRule(pattern map[string]any) (model.RecurrenceRule, bool) {
	kind, ok := pattern["type"].(string)
	if !ok {
		return model.RecurrenceRule{}, false
	}
	interval, ok := graphInt(pattern["interval"])
	if !ok {
		interval = 1
	}
	var days []int
	list, _ := pattern["daysOfWeek"].([]any)
	for _, d := range list[:min(len(list), 7)] {
		if day, ok := graphWeekday(d); ok {
			days = append(days, day)
		}
	}
	index := 1
	if name, ok := pattern["index"].(string); ok {
		if i, ok := graphIndexes[strings.ToLower(name)]; ok {
			index = i
		}
	}
	var dayOfMonth, month []int
	if d, ok := graphInt(pattern["dayOfMonth"]); ok {
		dayOfMonth = []int{d}
	}
	if m, ok := graphInt(pattern["month"]); ok {
		month = []int{m}
	}
	rule := model.RecurrenceRule{Interval: interval, WeekStart: 1}
	switch kind {
	case "daily":
		rule.Freq = model.Daily
	case "weekly":
		if len(days) == 0 {
			return model.RecurrenceRule{}, false
		}
		rule.Freq = model.Weekly
		for _, d := range days {
			rule.ByDay = append(rule.ByDay, model.WeekdayNum{Weekday: d})
		}
		if start, ok := graphWeekday(pattern["firstDayOfWeek"]); ok {
			rule.WeekStart = start
		}
	case "absoluteMonthly", "absoluteYearly":
		yearly := kind == "absoluteYearly"
		if len(dayOfMonth) == 0 || (yearly && len(month) == 0) {
			return model.RecurrenceRule{}, false
		}
		rule.Freq, rule.ByMonthDay = model.Monthly, dayOfMonth
		if yearly {
			rule.Freq, rule.ByMonth = model.Yearly, month
		}
	case "relativeMonthly", "relativeYearly":
		yearly := kind == "relativeYearly"
		if (yearly && len(month) == 0) || len(days) == 0 {
			return model.RecurrenceRule{}, false
		}
		rule.Freq = model.Monthly
		if yearly {
			rule.Freq, rule.ByMonth = model.Yearly, month
		}
		if len(days) == 1 {
			rule.ByDay = []model.WeekdayNum{{Weekday: days[0], Ordinal: index}}
		} else {
			for _, d := range days {
				rule.ByDay = append(rule.ByDay, model.WeekdayNum{Weekday: d})
			}
			rule.BySetPos = []int{index}
		}
	default:
		return model.RecurrenceRule{}, false
	}
	return rule, true
}

// graphInt is a JSON number as an int, within ±1,000,000 (cut toward zero); false for anything
// else.
func graphInt(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < -1_000_000 || f > 1_000_000 {
		return 0, false
	}
	return int(f), true
}

// graphDate is "yyyy-MM-dd" as a date.
func graphDate(v any) (model.EventTime, bool) {
	s, ok := v.(string)
	if !ok || len(s) != 10 {
		return model.EventTime{}, false
	}
	parts := strings.Split(s, "-")
	if len(parts) != 3 {
		return model.EventTime{}, false
	}
	y, ok1 := digits(parts[0])
	m, ok2 := digits(parts[1])
	d, ok3 := digits(parts[2])
	if !ok1 || !ok2 || !ok3 {
		return model.EventTime{}, false
	}
	if y < 1 || y > 9999 || m < 1 || m > 12 || d < 1 || d > 31 {
		return model.EventTime{}, false
	}
	return model.DateOnly(y, m, d), true
}

// MARK: Writing

// graphWall is a date in a time's own clock, with its ISO weekday.
type graphWall struct {
	year, month, day, weekday int
}

// graphRecurrence is the recurrence for rule over a series starting at start, in the Windows (or
// IANA) zone; false when Graph's patterns cannot hold the rule.
func graphRecurrence(rule model.RecurrenceRule, start model.EventTime, zone string) (map[string]any, bool) {
	if len(rule.ByHour)+len(rule.ByMinute)+len(rule.ByYearDay)+len(rule.ByWeekNo) > 0 {
		return nil, false
	}
	w, ok := graphWallDate(start, nil)
	if !ok {
		return nil, false
	}
	pattern, ok := graphPattern(rule, w)
	if !ok {
		return nil, false
	}
	pattern["interval"] = max(rule.Interval, 1)
	rng := map[string]any{"startDate": graphDateText(w), "recurrenceTimeZone": zone}
	switch {
	case rule.Count != nil:
		rng["type"], rng["numberOfOccurrences"] = "numbered", *rule.Count
	case rule.Until != nil:
		end, ok := graphWallDate(*rule.Until, graphClock(start, zone))
		if !ok {
			return nil, false
		}
		rng["type"], rng["endDate"] = "endDate", graphDateText(end)
	default:
		rng["type"] = "noEnd"
	}
	return map[string]any{"pattern": pattern, "range": rng}, true
}

func graphPattern(rule model.RecurrenceRule, w graphWall) (map[string]any, bool) {
	plain := true
	for _, d := range rule.ByDay {
		plain = plain && d.Ordinal == 0
	}
	switch rule.Freq {
	case model.Daily:
		if len(rule.ByDay)+len(rule.ByMonthDay)+len(rule.ByMonth)+len(rule.BySetPos) > 0 {
			return nil, false
		}
		return map[string]any{"type": "daily"}, true
	case model.Weekly:
		if !plain || len(rule.ByMonthDay)+len(rule.ByMonth)+len(rule.BySetPos) > 0 {
			return nil, false
		}
		days := []int{w.weekday}
		if len(rule.ByDay) > 0 {
			days = nil
			for _, d := range rule.ByDay {
				days = append(days, d.Weekday)
			}
		}
		weekStart := rule.WeekStart
		if weekStart < 1 || weekStart > 7 {
			weekStart = 1
		}
		return map[string]any{"type": "weekly", "daysOfWeek": graphDayNames(days), "firstDayOfWeek": graphWeekdays[weekStart-1]}, true
	case model.Monthly, model.Yearly:
		return graphCalendarPattern(rule, w)
	}
	return nil, false
}

// graphCalendarPattern is a monthly or yearly rule as a relative or absolute pattern.
func graphCalendarPattern(rule model.RecurrenceRule, w graphWall) (map[string]any, bool) {
	yearly := rule.Freq == model.Yearly
	if (yearly && len(rule.ByMonth) > 1) || (!yearly && len(rule.ByMonth) > 0) {
		return nil, false
	}
	month := w.month
	if len(rule.ByMonth) > 0 {
		month = rule.ByMonth[0]
	}
	if relative, ok := graphRelative(rule); ok {
		relative["type"] = "relativeMonthly"
		if yearly {
			relative["type"], relative["month"] = "relativeYearly", month
		}
		return relative, true
	}
	if len(rule.ByDay) > 0 || len(rule.BySetPos) > 0 || len(rule.ByMonthDay) > 1 {
		return nil, false
	}
	day := w.day
	if len(rule.ByMonthDay) > 0 {
		day = rule.ByMonthDay[0]
	}
	if day < 1 || day > 31 {
		return nil, false
	}
	absolute := map[string]any{"type": "absoluteMonthly", "dayOfMonth": day}
	if yearly {
		absolute["type"], absolute["month"] = "absoluteYearly", month
	}
	return absolute, true
}

// graphRelative is days with an index, from one ordinal day or plain days with one BYSETPOS;
// false when the rule is not relative, or is past what Graph holds.
func graphRelative(rule model.RecurrenceRule) (map[string]any, bool) {
	if len(rule.ByDay) == 0 || len(rule.ByMonthDay) > 0 {
		return nil, false
	}
	var index int
	var days []int
	plain := true
	for _, d := range rule.ByDay {
		plain = plain && d.Ordinal == 0
	}
	switch {
	case len(rule.ByDay) == 1 && rule.ByDay[0].Ordinal != 0 && len(rule.BySetPos) == 0:
		index, days = rule.ByDay[0].Ordinal, []int{rule.ByDay[0].Weekday}
	case plain && len(rule.BySetPos) == 1:
		index = rule.BySetPos[0]
		for _, d := range rule.ByDay {
			days = append(days, d.Weekday)
		}
	default:
		return nil, false
	}
	for name, i := range graphIndexes {
		if i == index {
			return map[string]any{"daysOfWeek": graphDayNames(days), "index": name}, true
		}
	}
	return nil, false
}

func graphDayNames(days []int) []string {
	out := []string{}
	for _, d := range days {
		if d >= 1 && d <= 7 {
			out = append(out, graphWeekdays[d-1])
		}
	}
	return out
}

// graphClock is the zone a series starting at start keeps its dates in: the start's own, else
// Graph's zone; UTC for an instant, nil when neither is known.
func graphClock(start model.EventTime, zone string) *time.Location {
	tzid := zone
	switch start.Kind {
	case model.TimeZoned:
		tzid = start.Zone
	case model.TimeUTC:
		return time.UTC
	}
	for _, candidate := range []string{tzid, zone} {
		if loc, ok := graphLocation(candidate); ok {
			return loc
		}
	}
	return nil
}

// graphLocation is the zone a name (IANA or Windows) resolves to.
func graphLocation(name string) (*time.Location, bool) {
	if name == "" || len(name) > 128 {
		return nil, false
	}
	z := model.ResolveZone(name, nil)
	if z.Kind != model.ZoneIANA {
		return nil, false
	}
	loc, err := time.LoadLocation(z.IANA)
	return loc, err == nil
}

// graphWallDate is the date a time falls on in its own clock, with its ISO weekday; an instant's
// date is taken in clock (UTC when nil).
func graphWallDate(t model.EventTime, clock *time.Location) (graphWall, bool) {
	if clock == nil {
		clock = time.UTC
	}
	var y, m, d int
	switch t.Kind {
	case model.TimeDate, model.TimeFloating, model.TimeZoned:
		y, m, d = t.Wall.Year, t.Wall.Month, t.Wall.Day
	case model.TimeUTC:
		at := time.Unix(t.UTC, 0).In(clock)
		y, m, d = at.Year(), int(at.Month()), at.Day()
	default:
		return graphWall{}, false
	}
	if y < 1 || y > 9999 || m < 1 || m > 12 || d < 1 || d > 31 {
		return graphWall{}, false
	}
	noon := time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.UTC)
	if noon.Day() != d {
		return graphWall{}, false
	}
	weekday := (int(noon.Weekday())+6)%7 + 1
	return graphWall{year: y, month: m, day: d, weekday: weekday}, true
}

func graphDateText(w graphWall) string { return fmt.Sprintf("%04d-%02d-%02d", w.year, w.month, w.day) }
