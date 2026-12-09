// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"slices"
)

// expanderBudget is the units of work one expansion may take: every day and candidate looked
// at costs one.
const expanderBudget = 200_000

// countWork is a cost test's count of the work an expansion or a zone lookup takes, by loop;
// nil, and so nothing, outside one.
var countWork func(loop string, n int)

func counted(loop string, n int) {
	if countWork != nil {
		countWork(loop, n)
	}
}

type ordinalScope int

const (
	_ ordinalScope = iota // no scope
	scopeMonth
	scopeYear
)

// ruleExpander expands an RRULE in wall time (RFC 5545 §3.3.10): each period's days are
// filtered by the BYxxx parts that apply to the frequency (which both expands and limits),
// crossed with the times, and BYSETPOS picks from the period last. Expansion stops when the
// budget runs out. A rule in another calendar scale than the Gregorian (RFC 7529), or of a
// frequency the reader refuses, gives DTSTART only; with RSCALE=GREGORIAN, SKIP moves a day the
// month lacks.
type ruleExpander struct {
	rule       RecurrenceRule
	start      wallTime
	dateOnly   bool
	startDate  civilDate
	byMonth    []int
	byMonthDay []int
	byDay      []WeekdayNum
	hours      []int
	minutes    []int
	seconds    []int
	// skipMove is SKIP's move for a day of the month that a month lacks, when it applies.
	skipMove   Skip
	scope      ordinalScope
	weekAnchor int
}

func newRuleExpander(rule RecurrenceRule, start wallTime, dateOnly bool) *ruleExpander {
	rule = rule.Clamped()
	date := start.date()
	e := &ruleExpander{rule: rule, start: start, dateOnly: dateOnly, startDate: date,
		byMonth: rule.ByMonth, byMonthDay: rule.ByMonthDay, byDay: rule.ByDay}
	switch {
	case rule.Freq == Yearly && len(rule.ByWeekNo) == 0 && len(rule.ByYearDay) == 0 && len(rule.ByMonthDay) == 0 && len(rule.ByDay) == 0:
		if len(e.byMonth) == 0 {
			e.byMonth = []int{date.month}
		}
		e.byMonthDay = []int{date.day}
	case rule.Freq == Monthly && len(rule.ByMonthDay) == 0 && len(rule.ByDay) == 0:
		e.byMonthDay = []int{date.day}
	case rule.Freq == Weekly && len(rule.ByDay) == 0:
		e.byDay = []WeekdayNum{{Weekday: date.weekday()}}
	}
	pick := func(byRule []int, own int) []int {
		if dateOnly {
			return []int{0}
		}
		if len(byRule) == 0 {
			return []int{own}
		}
		return byRule
	}
	e.hours = pick(rule.ByHour, start.hour())
	e.minutes = pick(rule.ByMinute, start.minute())
	var secs []int
	for _, s := range rule.BySecond {
		if s = min(s, 59); !slices.Contains(secs, s) {
			secs = append(secs, s)
		}
	}
	slices.Sort(secs)
	e.seconds = pick(secs, start.second())
	skips := rule.RScale == gregorian && (rule.Freq == Monthly || rule.Freq == Yearly) &&
		len(rule.ByWeekNo) == 0 && len(rule.ByYearDay) == 0
	if skips && rule.Skip != "" && rule.Skip != SkipOmit {
		e.skipMove = rule.Skip
	}
	switch {
	case rule.Freq == Monthly:
		e.scope = scopeMonth
	case rule.Freq == Yearly && len(rule.ByMonth) > 0:
		e.scope = scopeMonth
	case rule.Freq == Yearly && len(rule.ByWeekNo) == 0:
		e.scope = scopeYear
	}
	e.weekAnchor = date.number - floorMod(date.weekday()-rule.WeekStart, 7)
	return e
}

// expand calls emit with each instance in order, DTSTART first, until COUNT, until, stopAfter,
// the budget, or emit returning false ends it. skipTo lets a rule without COUNT start near a
// window.
func (e *ruleExpander) expand(until *wallTime, stopAfter wallTime, skipTo *wallTime, budget *int, emit func(wallTime) bool) {
	before := *budget
	defer func() { counted("expand", before-*budget) }()
	var last wallTime
	hasLast := false
	emitted := 0
	offer := func(w wallTime) bool {
		if hasLast && w <= last {
			return true
		}
		if until != nil && w > *until {
			return false
		}
		emitted++
		last, hasLast = w, true
		if !emit(w) {
			return false
		}
		return e.rule.Count == nil || emitted < *e.rule.Count
	}
	if !offer(e.start) || !e.rule.isGregorian() || !e.rule.Freq.valid() {
		return
	}
	index := 0
	if e.rule.Count == nil {
		index = e.firstIndex(skipTo)
	}
	for *budget > 0 {
		*budget--
		p, ok := e.period(index)
		if !ok || p.firstWall() > stopAfter {
			return
		}
		candidates, ok := e.candidates(p, budget)
		if !ok {
			return
		}
		for _, w := range e.setPositions(candidates) {
			if !offer(w) {
				return
			}
		}
		index++
	}
}

type period struct {
	firstDay, dayCount int
	hour               int // -1 for none
}

func (p period) firstWall() wallTime {
	return wallTime(p.firstDay*secondsPerDay + max(p.hour, 0)*3_600)
}

func (e *ruleExpander) period(index int) (period, bool) {
	step := index * e.rule.Interval
	var found period
	switch e.rule.Freq {
	case Yearly:
		year := e.startDate.year + step
		if !validYear(year) {
			return period{}, false
		}
		found = period{firstDay: dayNumber(year, 1, 1), dayCount: daysInYear(year), hour: -1}
	case Monthly:
		months := e.startDate.year*12 + e.startDate.month - 1 + step
		year := floorDiv(months, 12)
		month := floorMod(months, 12) + 1
		if !validYear(year) {
			return period{}, false
		}
		found = period{firstDay: dayNumber(year, month, 1), dayCount: daysInMonth(year, month), hour: -1}
	case Weekly:
		found = period{firstDay: e.weekAnchor + step*7, dayCount: 7, hour: -1}
	case Daily:
		found = period{firstDay: e.startDate.number + step, dayCount: 1, hour: -1}
	default:
		hour := floorDiv(int(e.start), 3_600) + step
		found = period{firstDay: floorDiv(hour, 24), dayCount: 1, hour: floorMod(hour, 24)}
	}
	if !validYear(dateOf(found.firstDay + found.dayCount - 1).year) {
		return period{}, false
	}
	return found, true
}

func (e *ruleExpander) firstIndex(target *wallTime) int {
	if target == nil || *target <= e.start {
		return 0
	}
	date := target.date()
	var periods int
	switch e.rule.Freq {
	case Yearly:
		periods = date.year - e.startDate.year
	case Monthly:
		periods = (date.year-e.startDate.year)*12 + date.month - e.startDate.month
	case Weekly:
		periods = (date.number - e.weekAnchor) / 7
	case Daily:
		periods = date.number - e.startDate.number
	default:
		periods = floorDiv(int(*target), 3_600) - floorDiv(int(e.start), 3_600)
	}
	return max(0, periods/e.rule.Interval-1)
}

func (e *ruleExpander) candidates(p period, budget *int) ([]wallTime, bool) {
	var days []civilDate
	for number := p.firstDay; number < p.firstDay+p.dayCount; number++ {
		*budget--
		if *budget <= 0 {
			return nil, false
		}
		if d := dateOf(number); e.matches(d) {
			days = append(days, d)
		}
	}
	if e.skipMove != "" {
		days = e.withSkipped(days, p, budget)
		if *budget <= 0 {
			return nil, false
		}
	}
	hours := e.hours
	if p.hour >= 0 {
		hours = nil
		if len(e.rule.ByHour) == 0 || slices.Contains(e.rule.ByHour, p.hour) {
			if e.dateOnly {
				hours = []int{0}
			} else {
				hours = []int{p.hour}
			}
		}
	}
	var walls []wallTime
	for _, d := range days {
		for _, h := range hours {
			for _, m := range e.minutes {
				for _, s := range e.seconds {
					*budget--
					if *budget <= 0 {
						return nil, false
					}
					walls = append(walls, wallTime(d.number*secondsPerDay+h*3_600+m*60+s))
				}
			}
		}
	}
	return walls, true
}

// withSkipped is days with the days SKIP gives added, in order and without duplicates.
func (e *ruleExpander) withSkipped(days []civilDate, p period, budget *int) []civilDate {
	moved := e.skipped(p, budget)
	if len(moved) == 0 {
		return days
	}
	var out []civilDate
	for _, d := range append(days, moved...) {
		if !slices.ContainsFunc(out, func(o civilDate) bool { return o.number == d.number }) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b civilDate) int { return a.number - b.number })
	return out
}

// skipped is the days SKIP gives for the days of the month the period's months lack (RFC 7529
// §3.1.2). A day past the end (31 in April) goes back to the month's last day or forward to the
// next month's first; one counted from the end that lies before the start (−31 in April) goes
// back to the previous month's last day or forward to the month's first. They still pass BYDAY.
func (e *ruleExpander) skipped(p period, budget *int) []civilDate {
	first := dateOf(p.firstDay)
	type yearMonth struct{ year, month int }
	var months []yearMonth
	if e.rule.Freq == Monthly {
		if len(e.byMonth) == 0 || slices.Contains(e.byMonth, first.month) {
			months = []yearMonth{{first.year, first.month}}
		}
	} else {
		list := e.byMonth
		if len(list) == 0 {
			list = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
		}
		for _, m := range list {
			months = append(months, yearMonth{first.year, m})
		}
	}
	var moved []civilDate
	for _, ym := range months {
		*budget--
		length := daysInMonth(ym.year, ym.month)
		if *budget <= 0 {
			continue
		}
		opening := dayNumber(ym.year, ym.month, 1)
		last := opening + length - 1
		var numbers []int
		if slices.ContainsFunc(e.byMonthDay, func(d int) bool { return d > length }) {
			if e.skipMove == SkipForward {
				numbers = append(numbers, last+1)
			} else {
				numbers = append(numbers, last)
			}
		}
		if slices.ContainsFunc(e.byMonthDay, func(d int) bool { return d < -length }) {
			if e.skipMove == SkipForward {
				numbers = append(numbers, opening)
			} else {
				numbers = append(numbers, opening-1)
			}
		}
		for _, n := range numbers {
			d := dateOf(n)
			if len(e.byDay) == 0 || slices.ContainsFunc(e.byDay, func(w WeekdayNum) bool { return e.weekdayMatches(w, d) }) {
				moved = append(moved, d)
			}
		}
	}
	return moved
}

func (e *ruleExpander) setPositions(candidates []wallTime) []wallTime {
	if len(e.rule.BySetPos) == 0 {
		return candidates
	}
	var picked []wallTime
	for _, position := range e.rule.BySetPos {
		i := position - 1
		if position < 0 {
			i = len(candidates) + position
		}
		if i >= 0 && i < len(candidates) && !slices.Contains(picked, candidates[i]) {
			picked = append(picked, candidates[i])
		}
	}
	slices.Sort(picked)
	return picked
}

func (e *ruleExpander) matches(d civilDate) bool {
	r := e.rule
	return (len(e.byMonth) == 0 || slices.Contains(e.byMonth, d.month)) &&
		(r.Freq != Yearly || len(r.ByWeekNo) == 0 || e.weekNoMatches(d)) &&
		((r.Freq != Yearly && r.Freq != Hourly) || len(r.ByYearDay) == 0 || e.yearDayMatches(d)) &&
		(r.Freq == Weekly || len(e.byMonthDay) == 0 || e.monthDayMatches(d)) &&
		(len(e.byDay) == 0 || slices.ContainsFunc(e.byDay, func(w WeekdayNum) bool { return e.weekdayMatches(w, d) }))
}

func (e *ruleExpander) monthDayMatches(d civilDate) bool {
	length := daysInMonth(d.year, d.month)
	return slices.ContainsFunc(e.byMonthDay, func(v int) bool {
		if v > 0 {
			return v == d.day
		}
		return length+v+1 == d.day
	})
}

func (e *ruleExpander) yearDayMatches(d civilDate) bool {
	length := daysInYear(d.year)
	day := d.dayOfYear()
	return slices.ContainsFunc(e.rule.ByYearDay, func(v int) bool {
		if v > 0 {
			return v == day
		}
		return length+v+1 == day
	})
}

func (e *ruleExpander) weekdayMatches(entry WeekdayNum, d civilDate) bool {
	if entry.Weekday != d.weekday() {
		return false
	}
	if entry.Ordinal == 0 {
		return true
	}
	var position, length int
	switch e.scope {
	case scopeMonth:
		position, length = d.day, daysInMonth(d.year, d.month)
	case scopeYear:
		position, length = d.dayOfYear(), daysInYear(d.year)
	default:
		return true
	}
	if entry.Ordinal > 0 {
		return (position-1)/7+1 == entry.Ordinal
	}
	return (length-position)/7+1 == -entry.Ordinal
}

// Week numbers: week 1 is the first week, starting on WKST, with four days of the year.

func (e *ruleExpander) weekNoMatches(d civilDate) bool {
	year := d.year
	first := e.weekOneStart(year)
	if d.number < first {
		year--
		first = e.weekOneStart(year)
	} else if d.number >= e.weekOneStart(year+1) {
		year++
		first = e.weekOneStart(year)
	}
	total := (e.weekOneStart(year+1) - first) / 7
	number := (d.number-first)/7 + 1
	return slices.ContainsFunc(e.rule.ByWeekNo, func(v int) bool {
		if v > 0 {
			return v == number
		}
		return total+v+1 == number
	})
}

func (e *ruleExpander) weekOneStart(year int) int {
	januaryFirst := dayNumber(year, 1, 1)
	intoWeek := floorMod(weekdayOf(januaryFirst)-e.rule.WeekStart, 7)
	if intoWeek <= 3 {
		return januaryFirst - intoWeek
	}
	return januaryFirst - intoWeek + 7
}
