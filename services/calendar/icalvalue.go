// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// iCalendar values (RFC 5545 § 3.3) read and written: DATE, DATE-TIME, DURATION and UTC-OFFSET.
// Every reader reports false for a malformed value; RECUR is the model's (ParseRule, String).

// trimBlanks is text without the spaces and tabs around it.
func trimBlanks(text string) string {
	return strings.TrimFunc(text, func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
}

// digits is a run of one to nine ASCII digits.
func digits(text string) (int, bool) {
	if text == "" || len(text) > 9 {
		return 0, false
	}
	n := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func daysIn(year, month int) int {
	switch month {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

// date reads yyyyMMdd.
func date(text string) (model.EventTime, bool) {
	if len(text) != 8 {
		return model.EventTime{}, false
	}
	year, ok1 := digits(text[:4])
	month, ok2 := digits(text[4:6])
	day, ok3 := digits(text[6:])
	if !ok1 || !ok2 || !ok3 || year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 || day > daysIn(year, month) {
		return model.EventTime{}, false
	}
	return model.DateOnly(year, month, day), true
}

// dateTime reads yyyyMMddTHHmmss with an optional Z: the wall time and whether it is UTC. A leap
// second reads as 59.
func dateTime(text string) (model.CivilTime, bool, bool) {
	utc := strings.HasSuffix(text, "Z") || strings.HasSuffix(text, "z")
	body := text
	if utc {
		body = text[:len(text)-1]
	}
	if len(body) != 15 || (body[8] != 'T' && body[8] != 't') {
		return model.CivilTime{}, false, false
	}
	day, ok := date(body[:8])
	hour, ok1 := digits(body[9:11])
	minute, ok2 := digits(body[11:13])
	second, ok3 := digits(body[13:])
	if !ok || !ok1 || !ok2 || !ok3 || hour > 23 || minute > 59 || second > 60 {
		return model.CivilTime{}, false, false
	}
	w := day.Wall
	w.Hour, w.Minute, w.Second = hour, minute, min(second, 59)
	return w, utc, true
}

// civilUTC is a valid wall time read as if it were UTC.
func civilUTC(w model.CivilTime) time.Time {
	return time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC)
}

// civilOf is the wall time of an instant on a clock.
func civilOf(at time.Time) model.CivilTime {
	return model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: at.Hour(), Minute: at.Minute(), Second: at.Second()}
}

// timeText is one DATE or DATE-TIME: eight digits are a date; a Z time is UTC; a TZID the system
// or the Windows table knows names that zone, one of the object's VTIMEZONEs keeps its TZID, any
// other is floating, as is a time without one.
func timeText(text, tzid string, hasTZID bool, zones map[string]model.ZoneRules) (model.EventTime, bool) {
	text = trimBlanks(text)
	if len(text) == 8 {
		return date(text)
	}
	w, utc, ok := dateTime(text)
	if !ok {
		return model.EventTime{}, false
	}
	if utc {
		return model.UTCTime(civilUTC(w)), true
	}
	if !hasTZID {
		return model.Floating(w), true
	}
	switch resolved := model.ResolveZone(tzid, zones); resolved.Kind {
	case model.ZoneIANA:
		return model.Zoned(w, resolved.IANA), true
	case model.ZoneRulesKind:
		return model.Zoned(w, tzid), true
	default:
		return model.Floating(w), true
	}
}

// TimeOf is the time a DTSTART, DTEND, RECURRENCE-ID or UNTIL-like property holds; VALUE=DATE
// reads a date.
func TimeOf(p ical.Property, zones map[string]model.ZoneRules) (model.EventTime, bool) {
	if strings.EqualFold(p.Param("VALUE"), "DATE") {
		return date(trimBlanks(p.Value))
	}
	tzid, has := p.LookupParam("TZID")
	return timeText(p.Value, tzid, has, zones)
}

// times is the times of an RDATE or EXDATE line (a PERIOD counts by its start), at most limit.
func times(p ical.Property, zones map[string]model.ZoneRules, limit int) []model.EventTime {
	isDate := strings.EqualFold(p.Param("VALUE"), "DATE")
	tzid, has := p.LookupParam("TZID")
	var out []model.EventTime
	for i, part := range strings.Split(p.Value, ",") {
		if i == limit {
			break
		}
		start, _, _ := strings.Cut(part, "/")
		var t model.EventTime
		var ok bool
		if isDate {
			t, ok = date(start)
		} else {
			t, ok = timeText(start, tzid, has, zones)
		}
		if ok {
			out = append(out, t)
		}
	}
	return out
}

// duration is a DURATION in seconds (-P1DT2H, PT15M, P1W), a day counted as 86,400 seconds.
func duration(text string) (int64, bool) {
	days, seconds, ok := durationParts(text)
	return int64(days)*86_400 + seconds, ok
}

// The most a DURATION's part says: a hundred years.
const (
	maxDurationDays          = 100 * 366
	maxDurationSeconds int64 = maxDurationDays * 86_400
)

// durationParts is a DURATION as its nominal days (W and D: whole days on the calendar, however
// long the clock makes them) and its exact seconds (H, M and S), both with its sign (RFC 5545 §
// 3.3.6). Each part is clamped to a hundred years.
func durationParts(text string) (int, int64, bool) {
	body := strings.ToUpper(trimBlanks(text))
	sign := 1
	if strings.HasPrefix(body, "-") {
		sign = -1
	}
	if strings.HasPrefix(body, "-") || strings.HasPrefix(body, "+") {
		body = body[1:]
	}
	if !strings.HasPrefix(body, "P") || len(body) < 3 || len(body) > 40 {
		return 0, 0, false
	}
	days, seconds := 0, int64(0)
	number := ""
	inTime, any := false, false
	for _, r := range body[1:] {
		switch {
		case r >= '0' && r <= '9':
			number += string(r)
		case r == 'T' && number == "" && !inTime:
			inTime = true
		default:
			value, ok := digits(number)
			unit, known := durationUnit(r, inTime)
			if !ok || !known {
				return 0, 0, false
			}
			if inTime {
				seconds = min(seconds+int64(value)*int64(unit), maxDurationSeconds)
			} else {
				days = int(min(int64(days)+int64(value)*int64(unit)/86_400, maxDurationDays))
			}
			number, any = "", true
		}
	}
	if !any || number != "" {
		return 0, 0, false
	}
	return sign * days, int64(sign) * seconds, true
}

// durationUnit is the seconds of a DURATION unit: W and D before the T, H, M and S after it.
func durationUnit(r rune, inTime bool) (int, bool) {
	switch {
	case r == 'W' && !inTime:
		return 604_800, true
	case r == 'D' && !inTime:
		return 86_400, true
	case r == 'H' && inTime:
		return 3_600, true
	case r == 'M' && inTime:
		return 60, true
	case r == 'S' && inTime:
		return 1, true
	}
	return 0, false
}

// offset is a UTC-OFFSET (+0100, -053000) in seconds east of UTC.
func offset(text string) (int, bool) {
	body := trimBlanks(text)
	if body == "" || (body[0] != '+' && body[0] != '-') {
		return 0, false
	}
	rest := body[1:]
	if len(rest) != 4 && len(rest) != 6 {
		return 0, false
	}
	hours, ok1 := digits(rest[:2])
	minutes, ok2 := digits(rest[2:4])
	seconds, ok3 := 0, true
	if len(rest) == 6 {
		seconds, ok3 = digits(rest[4:])
	}
	if !ok1 || !ok2 || !ok3 || hours > 23 || minutes > 59 || seconds > 59 {
		return 0, false
	}
	total := hours*3_600 + minutes*60 + seconds
	if body[0] == '-' {
		total = -total
	}
	return total, true
}

// offsetText is a UTC-OFFSET: +0100, or +053045 with seconds.
func offsetText(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign, seconds = "-", -seconds
	}
	text := fmt.Sprintf("%s%02d%02d", sign, seconds/3_600, seconds%3_600/60)
	if seconds%60 != 0 {
		text += fmt.Sprintf("%02d", seconds%60)
	}
	return text
}

func dateText(year, month, day int) string { return fmt.Sprintf("%04d%02d%02d", year, month, day) }

func wallText(w model.CivilTime) string {
	return fmt.Sprintf("%04d%02d%02dT%02d%02d%02d", w.Year, w.Month, w.Day, w.Hour, w.Minute, w.Second)
}

func utcText(at time.Time) string { return wallText(civilOf(at.UTC())) + "Z" }

// TimeProperty is a DTSTART, DTEND, RECURRENCE-ID or EXDATE line for t.
func TimeProperty(name string, t model.EventTime) ical.Property {
	switch t.Kind {
	case model.TimeDate:
		return ical.NewProperty(name, dateText(t.Wall.Year, t.Wall.Month, t.Wall.Day), ical.Parameter{Name: "VALUE", Values: []string{"DATE"}})
	case model.TimeFloating:
		return ical.NewProperty(name, wallText(t.Wall))
	case model.TimeZoned:
		return ical.NewProperty(name, wallText(t.Wall), ical.Parameter{Name: "TZID", Values: []string{t.Zone}})
	default:
		return ical.NewProperty(name, utcText(time.Unix(t.UTC, 0)))
	}
}

// triggerText is a trigger minutes before the start.
func triggerText(minutes int) string {
	if minutes <= 0 {
		return "PT0S"
	}
	return "-PT" + strconv.Itoa(minutes) + "M"
}
