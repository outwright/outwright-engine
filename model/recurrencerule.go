// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// WeekdayNum is a BYDAY entry: a weekday, with an ordinal for "the second Monday" or "the last
// Friday".
type WeekdayNum struct {
	// Weekday is the ISO weekday: 1 = Monday ... 7 = Sunday.
	Weekday int `json:"weekday"`
	// Ordinal is 0 for every such weekday; ±1...53 counts from the start or the end of the month
	// or year.
	Ordinal int `json:"ordinal"`
}

// Frequency is an RRULE's FREQ. SECONDLY and MINUTELY are refused.
type Frequency string

// The frequencies a rule may have.
const (
	Yearly  Frequency = "YEARLY"
	Monthly Frequency = "MONTHLY"
	Weekly  Frequency = "WEEKLY"
	Daily   Frequency = "DAILY"
	Hourly  Frequency = "HOURLY"
)

func (f Frequency) valid() bool {
	switch f {
	case Yearly, Monthly, Weekly, Daily, Hourly:
		return true
	}
	return false
}

// Skip is what RFC 7529's SKIP does with a date the month does not have, such as 31 April. The
// empty Skip is SKIP absent, which is OMIT.
type Skip string

// The SKIP values.
const (
	SkipOmit     Skip = "OMIT"
	SkipBackward Skip = "BACKWARD"
	SkipForward  Skip = "FORWARD"
)

// RecurrenceRule is an RRULE (RFC 5545 §3.3.10), with RFC 7529's RSCALE and SKIP. Parts it does
// not know are kept as text, so a rule written back says what it said. A rule made in code is
// held to the reader's bounds by Clamped, which the expander and the JSON decoder apply.
type RecurrenceRule struct {
	Freq       Frequency    `json:"freq"`
	Interval   int          `json:"interval"`
	Count      *int         `json:"count,omitempty"`
	Until      *EventTime   `json:"until,omitempty"`
	ByDay      []WeekdayNum `json:"byDay,omitempty"`
	ByMonthDay []int        `json:"byMonthDay,omitempty"`
	ByMonth    []int        `json:"byMonth,omitempty"`
	BySetPos   []int        `json:"bySetPos,omitempty"`
	ByYearDay  []int        `json:"byYearDay,omitempty"`
	ByWeekNo   []int        `json:"byWeekNo,omitempty"`
	ByHour     []int        `json:"byHour,omitempty"`
	ByMinute   []int        `json:"byMinute,omitempty"`
	// BySecond is 0...60; 60, a leap second, expands as 59.
	BySecond []int `json:"bySecond,omitempty"`
	// WeekStart is WKST as an ISO weekday, Monday when absent.
	WeekStart int `json:"weekStart"`
	// RScale is RFC 7529's calendar scale, uppercased; empty when absent (Gregorian).
	RScale string `json:"rscale,omitempty"`
	Skip   Skip   `json:"skip,omitempty"`
	// OtherParts is every other part as its text (NAME=value), in the order it came.
	OtherParts []string `json:"otherParts,omitempty"`
}

// The bounds of a rule's text.
const (
	ruleMaxLength     = 2_048
	ruleMaxList       = 400
	ruleMaxInterval   = 10_000
	ruleMaxCount      = 100_000
	ruleMaxOtherParts = 16
	ruleMaxPartLength = 256
	gregorian         = "GREGORIAN"
)

var weekdayNames = []string{"MO", "TU", "WE", "TH", "FR", "SA", "SU"}

// knownParts are the parts a rule reads into its fields.
var knownParts = map[string]bool{
	"FREQ": true, "INTERVAL": true, "COUNT": true, "UNTIL": true, "BYDAY": true, "BYMONTHDAY": true, "BYMONTH": true,
	"BYSETPOS": true, "BYYEARDAY": true, "BYWEEKNO": true, "BYHOUR": true, "BYMINUTE": true, "BYSECOND": true,
	"WKST": true, "RSCALE": true, "SKIP": true,
}

// Clamped is the rule held to the reader's bounds: interval and count clamped, out-of-range
// values dropped, lists deduplicated, sorted and capped, an unfit scale or part dropped.
func (r RecurrenceRule) Clamped() RecurrenceRule {
	out := r
	out.Interval = min(max(r.Interval, 1), ruleMaxInterval)
	if r.Count != nil {
		out.Count = ptrTo(min(max(*r.Count, 1), ruleMaxCount))
	}
	if r.Until != nil {
		out.Until = ptrTo(*r.Until)
	}
	out.ByDay = keptDays(r.ByDay)
	out.ByMonthDay = keptValues(r.ByMonthDay, 1, 31, true)
	out.ByMonth = keptValues(r.ByMonth, 1, 12, false)
	out.BySetPos = keptValues(r.BySetPos, 1, 366, true)
	out.ByYearDay = keptValues(r.ByYearDay, 1, 366, true)
	out.ByWeekNo = keptValues(r.ByWeekNo, 1, 53, true)
	out.ByHour = keptValues(r.ByHour, 0, 23, false)
	out.ByMinute = keptValues(r.ByMinute, 0, 59, false)
	out.BySecond = keptValues(r.BySecond, 0, 60, false)
	if r.WeekStart < 1 || r.WeekStart > 7 {
		out.WeekStart = 1
	}
	out.RScale = ""
	if r.RScale != "" {
		out.RScale, _ = ruleScale(r.RScale)
	}
	switch r.Skip {
	case "", SkipOmit, SkipBackward, SkipForward:
	default:
		out.Skip = ""
	}
	otherScale := out.RScale != "" && out.RScale != gregorian
	out.OtherParts = keptParts(r.OtherParts, otherScale && len(out.ByMonth) == 0)
	return out
}

func ptrTo[T any](v T) *T { return &v }

// isGregorian: the rule can be laid out, having no calendar scale or the Gregorian one.
func (r RecurrenceRule) isGregorian() bool { return r.RScale == "" || r.RScale == gregorian }

// UnmarshalJSON reads a saved rule, which is hostile too: it goes through the same bounds as
// one read from text, and a frequency the reader refuses is refused.
func (r *RecurrenceRule) UnmarshalJSON(b []byte) error {
	type plain RecurrenceRule
	var read plain
	if err := json.Unmarshal(b, &read); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) || typeErr.Field != "skip" {
			return err
		}
		read.Skip = "" // an unreadable SKIP is no SKIP
	}
	if !read.Freq.valid() {
		return fmt.Errorf("model: a rule of frequency %q", read.Freq)
	}
	*r = RecurrenceRule(read).Clamped()
	return nil
}

// ParseRule reads an RRULE value; false when the text is malformed, a value is out of range, or
// FREQ is SECONDLY or MINUTELY.
func ParseRule(text string) (RecurrenceRule, bool) {
	parts, ok := ruleParts(text)
	if !ok {
		return RecurrenceRule{}, false
	}
	fields := map[string]string{}
	var others []string
	scale, hasScale := "", false
	for _, p := range parts {
		if p.name == "RSCALE" {
			scale, hasScale = strings.ToUpper(p.value), true
		}
	}
	for _, p := range parts {
		leapMonth := p.name == "BYMONTH" && strings.Contains(strings.ToUpper(p.value), "L")
		if knownParts[p.name] && !(leapMonth && hasScale && scale != gregorian) {
			fields[p.name] = strings.ToUpper(p.value)
		} else {
			others = append(others, p.name+"="+p.value)
		}
	}
	freqText, ok := fields["FREQ"]
	if !ok || !Frequency(freqText).valid() {
		return RecurrenceRule{}, false
	}
	field := func(name string) (string, bool) { v, ok := fields[name]; return v, ok }
	r := RecurrenceRule{Freq: Frequency(freqText), Interval: 1, WeekStart: 1, OtherParts: others}
	var bad bool
	number := func(name string, lo, hi int) *int {
		text, present := field(name)
		if !present {
			return nil
		}
		v, ok := ruleInteger(text)
		if !ok || v < lo || v > hi {
			bad = true
			return nil
		}
		return &v
	}
	list := func(name string, lo, hi int, signed bool) []int {
		text, present := field(name)
		if !present {
			return nil
		}
		v, ok := ruleList(text, lo, hi, signed)
		bad = bad || !ok
		return v
	}
	if v := number("INTERVAL", -ruleMaxInterval, ruleMaxInterval); v != nil {
		r.Interval = *v
	}
	r.Count = number("COUNT", 0, 1<<31-1)
	r.ByMonthDay = list("BYMONTHDAY", 1, 31, true)
	r.ByMonth = list("BYMONTH", 1, 12, false)
	r.BySetPos = list("BYSETPOS", 1, 366, true)
	r.ByYearDay = list("BYYEARDAY", 1, 366, true)
	r.ByWeekNo = list("BYWEEKNO", 1, 53, true)
	r.ByHour = list("BYHOUR", 0, 23, false)
	r.ByMinute = list("BYMINUTE", 0, 59, false)
	r.BySecond = list("BYSECOND", 0, 60, false)
	if text, present := field("BYDAY"); present {
		days, ok := ruleWeekdays(text)
		bad = bad || !ok
		r.ByDay = days
	}
	if text, present := field("WKST"); present {
		i := slices.Index(weekdayNames, text)
		bad = bad || i < 0
		r.WeekStart = i + 1
	}
	if text, present := field("UNTIL"); present {
		until, ok := ruleUntil(text)
		bad = bad || !ok
		r.Until = &until
	}
	if hasScale {
		s, ok := ruleScale(scale)
		bad = bad || !ok
		r.RScale = s
	}
	if text, present := field("SKIP"); present {
		switch Skip(text) {
		case SkipOmit, SkipBackward, SkipForward:
			r.Skip = Skip(text)
		default:
			bad = true
		}
	}
	if bad {
		return RecurrenceRule{}, false
	}
	return r.Clamped(), true
}

// String is the rule's RRULE value. UNTIL is written as a date for a date, else in UTC (a
// floating or zoned UNTIL read as UTC's wall time); the parts the rule keeps as text come last,
// in their order.
func (r RecurrenceRule) String() string {
	parts := []string{"FREQ=" + string(r.Freq)}
	if r.RScale != "" {
		parts = append(parts, "RSCALE="+r.RScale)
	}
	if r.Interval != 1 && r.Interval != 0 {
		parts = append(parts, "INTERVAL="+strconv.Itoa(r.Interval))
	}
	if r.Count != nil {
		parts = append(parts, "COUNT="+strconv.Itoa(*r.Count))
	}
	if r.Until != nil {
		if text, ok := untilText(*r.Until); ok {
			parts = append(parts, "UNTIL="+text)
		}
	}
	var days []string
	for _, d := range r.ByDay {
		if d.Weekday < 1 || d.Weekday > 7 {
			continue
		}
		ordinal := ""
		if d.Ordinal != 0 {
			ordinal = strconv.Itoa(d.Ordinal)
		}
		days = append(days, ordinal+weekdayNames[d.Weekday-1])
	}
	if len(days) > 0 {
		parts = append(parts, "BYDAY="+strings.Join(days, ","))
	}
	list := func(name string, values []int) {
		if len(values) == 0 {
			return
		}
		texts := make([]string, len(values))
		for i, v := range values {
			texts[i] = strconv.Itoa(v)
		}
		parts = append(parts, name+"="+strings.Join(texts, ","))
	}
	list("BYMONTHDAY", r.ByMonthDay)
	list("BYMONTH", r.ByMonth)
	list("BYYEARDAY", r.ByYearDay)
	list("BYWEEKNO", r.ByWeekNo)
	list("BYHOUR", r.ByHour)
	list("BYMINUTE", r.ByMinute)
	list("BYSECOND", r.BySecond)
	list("BYSETPOS", r.BySetPos)
	if r.WeekStart > 1 && r.WeekStart <= 7 {
		parts = append(parts, "WKST="+weekdayNames[r.WeekStart-1])
	}
	if r.Skip != "" {
		parts = append(parts, "SKIP="+string(r.Skip))
	}
	parts = append(parts, r.OtherParts...)
	return strings.Join(parts, ";")
}

func untilText(t EventTime) (string, bool) {
	if t.Kind == TimeDate {
		return fmt.Sprintf("%04d%02d%02d", t.Wall.Year, t.Wall.Month, t.Wall.Day), true
	}
	at, ok := t.Instant(time.UTC, nil)
	if !ok {
		return "", false
	}
	return at.UTC().Format("20060102T150405Z"), true
}

type rulePart struct{ name, value string }

// ruleParts is a rule's parts in order, each name uppercased and its value trimmed as it came;
// false when one has no "=".
func ruleParts(text string) ([]rulePart, bool) {
	if len(text) > ruleMaxLength {
		return nil, false
	}
	body := text
	if len(body) >= 6 && strings.EqualFold(body[:6], "RRULE:") {
		body = body[6:]
	}
	var parts []rulePart
	for _, part := range strings.Split(body, ";") {
		if part == "" {
			continue
		}
		if len(parts) == 64 {
			break
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			return nil, false
		}
		parts = append(parts, rulePart{strings.ToUpper(trimBlanks(name)), trimBlanks(value)})
	}
	return parts, true
}

// trimBlanks trims spaces and tabs, as Swift's .whitespaces does.
func trimBlanks(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
}

// isRulePart: an other part fit to keep is a name of letters, digits and hyphens, and a value
// without control characters, ";" or `"`, capped in length.
func isRulePart(text string) bool {
	if len(text) > ruleMaxPartLength {
		return false
	}
	name, value, ok := strings.Cut(text, "=")
	if !ok || name == "" || strings.IndexFunc(name, func(r rune) bool { return !isNameRune(r) }) >= 0 {
		return false
	}
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r == ';' || r == '"' || !isValueRune(r) {
			return false
		}
	}
	return true
}

// isValueRune refuses control and format characters, line and paragraph separators, and
// unassigned code points.
func isValueRune(r rune) bool {
	if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Cs) {
		return false
	}
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs, unicode.Co)
}

func isNameRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-'
}

// keptParts is other parts fit to keep, deduplicated in order and capped, with none that a
// field holds: BYMONTH only as a leap month (RFC 7529's 5L) of another calendar.
func keptParts(parts []string, leapMonths bool) []string {
	var kept []string
	for _, part := range parts[:min(len(parts), 64)] {
		if !isRulePart(part) || len(kept) >= ruleMaxOtherParts {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		name = strings.ToUpper(name)
		text := name + "=" + value
		if slices.Contains(kept, text) {
			continue
		}
		if knownParts[name] && !(name == "BYMONTH" && leapMonths && strings.Contains(strings.ToUpper(part), "L")) {
			continue
		}
		kept = append(kept, text)
	}
	return kept
}

// ruleScale is a calendar scale's name, uppercased: letters, digits and hyphens, at most 64.
func ruleScale(text string) (string, bool) {
	name := strings.ToUpper(text)
	if name == "" || len(name) > 64 || strings.IndexFunc(name, func(r rune) bool { return !isNameRune(r) }) >= 0 {
		return "", false
	}
	return name, true
}

func ruleInteger(text string) (int, bool) {
	digits := strings.TrimLeft(text, "+-")
	if len(text)-len(digits) > 1 || digits == "" || len(digits) > 9 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	if strings.HasPrefix(text, "-") {
		v = -v
	}
	return v, true
}

// ruleList is a list of values in range, either sign when signed, deduplicated and sorted.
func ruleList(text string, lo, hi int, signed bool) ([]int, bool) {
	var values []int
	for i, item := range strings.Split(text, ",") {
		if i == ruleMaxList {
			break
		}
		v, ok := ruleInteger(item)
		if !ok || !inRange(v, lo, hi, signed) {
			return nil, false
		}
		if !slices.Contains(values, v) {
			values = append(values, v)
		}
	}
	slices.Sort(values)
	return values, true
}

func inRange(v, lo, hi int, signed bool) bool {
	if signed && v < 0 {
		return v >= -hi && v <= -lo
	}
	return v >= lo && v <= hi
}

// keptValues is the values in range, deduplicated, sorted and capped; signed allows either sign.
func keptValues(values []int, lo, hi int, signed bool) []int {
	var kept []int
	for _, v := range values[:min(len(values), ruleMaxList)] {
		if inRange(v, lo, hi, signed) && !slices.Contains(kept, v) {
			kept = append(kept, v)
		}
	}
	slices.Sort(kept)
	return kept
}

// keptDays is weekdays 1...7 with ordinals within ±53, deduplicated in order and capped.
func keptDays(days []WeekdayNum) []WeekdayNum {
	var kept []WeekdayNum
	for _, d := range days[:min(len(days), ruleMaxList)] {
		if d.Weekday >= 1 && d.Weekday <= 7 && d.Ordinal >= -53 && d.Ordinal <= 53 && !slices.Contains(kept, d) {
			kept = append(kept, d)
		}
	}
	return kept
}

func ruleWeekdays(text string) ([]WeekdayNum, bool) {
	var days []WeekdayNum
	for i, item := range strings.Split(text, ",") {
		if i == ruleMaxList {
			break
		}
		d, ok := ruleWeekday(item)
		if !ok {
			return nil, false
		}
		if !slices.Contains(days, d) {
			days = append(days, d)
		}
	}
	return days, true
}

func ruleWeekday(item string) (WeekdayNum, bool) {
	if len(item) < 2 {
		return WeekdayNum{}, false
	}
	index := slices.Index(weekdayNames, item[len(item)-2:])
	if index < 0 {
		return WeekdayNum{}, false
	}
	prefix := item[:len(item)-2]
	if prefix == "" {
		return WeekdayNum{Weekday: index + 1}, true
	}
	ordinal, ok := ruleInteger(prefix)
	if !ok || ordinal == 0 || ordinal < -53 || ordinal > 53 {
		return WeekdayNum{}, false
	}
	return WeekdayNum{Weekday: index + 1, Ordinal: ordinal}, true
}

// ruleUntil is UNTIL as a date, a floating date-time or a UTC date-time.
func ruleUntil(text string) (EventTime, bool) {
	n := len(text)
	if n != 8 && n != 15 && n != 16 {
		return EventTime{}, false
	}
	year, ok1 := fixedDigits(text, 0, 4)
	month, ok2 := fixedDigits(text, 4, 2)
	day, ok3 := fixedDigits(text, 6, 2)
	if !ok1 || !ok2 || !ok3 {
		return EventTime{}, false
	}
	if _, ok := newWall(year, month, day, 0, 0, 0); !ok {
		return EventTime{}, false
	}
	if n == 8 {
		return DateOnly(year, month, day), true
	}
	hour, ok1 := fixedDigits(text, 9, 2)
	minute, ok2 := fixedDigits(text, 11, 2)
	second, ok3 := fixedDigits(text, 13, 2)
	if text[8] != 'T' || !ok1 || !ok2 || !ok3 {
		return EventTime{}, false
	}
	w, ok := newWall(year, month, day, hour, minute, second)
	if !ok {
		return EventTime{}, false
	}
	if n == 15 {
		return Floating(w.civil()), true
	}
	if text[15] != 'Z' {
		return EventTime{}, false
	}
	return EventTime{Kind: TimeUTC, UTC: int64(w)}, true
}

func fixedDigits(text string, offset, length int) (int, bool) {
	if offset+length > len(text) {
		return 0, false
	}
	v := 0
	for i := offset; i < offset+length; i++ {
		c := text[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}
