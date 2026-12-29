// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// OccurrenceCap is the most occurrences one layout gives.
const OccurrenceCap = 5_000

// listCap is the most RDATEs, EXDATEs and overrides of a series read.
const listCap = 5_000

// yearReach is how many years beyond the years asked for the series' own times can widen the
// zone years.
const yearReach = 200

// The instants a window without bounds spans: years 1 to 9999.
var (
	distantPast   = int64(dayNumber(1, 1, 1) * secondsPerDay)
	distantFuture = int64(dayNumber(9999, 12, 31)*secondsPerDay + secondsPerDay)
)

// Occurrences lays a series out as its occurrences overlapping [from, to), sorted by start: the
// rule and RDATEs, less EXDATEs, with overridden occurrences replaced (or dropped when
// cancelled). An override for this and later occurrences (RANGE=THISANDFUTURE) also gives every
// later occurrence its details, its length and its shift in wall time, until the next such
// override; an override of one occurrence still wins for it. Bounded: at most OccurrenceCap
// occurrences, and the rule's expansion stops at a fixed budget of work. phone is the zone
// all-day and floating times follow.
func Occurrences(series EventSeries, from, to time.Time, phone *time.Location) []Occurrence {
	lo, hi := from.Unix(), to.Unix()
	if lo >= hi {
		return nil
	}
	l := layoutFor(series, lo, hi, phone)
	l.skip(series)
	if series.Base != nil {
		l.addSeriesEvent(*series.Base, series)
	}
	keys := make([]int64, 0, len(l.overrides))
	for key := range l.overrides {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		o := l.overrides[key]
		if o.Details.Status == StatusCancelled || l.excluded[key] {
			continue
		}
		l.add(o.Details, o.RecurrenceID)
	}
	slices.SortStableFunc(l.found, func(a, b Occurrence) int {
		return cmp.Or(a.Start.Compare(b.Start), a.End.Compare(b.End))
	})
	return l.found[:min(len(l.found), OccurrenceCap)]
}

// InstancesAt is, for each of ats, whether the series has an instance starting then (an
// instance of its rule or an RDATE, less its EXDATEs; its overrides not read), and whether that
// is known: not when the rule's expansion spent its budget before reaching it. One expansion over
// the span of ats, however many they are.
func InstancesAt(series EventSeries, ats []time.Time, phone *time.Location) (is, known []bool) {
	is, known = make([]bool, len(ats)), make([]bool, len(ats))
	if len(ats) == 0 {
		return is, known
	}
	wanted := map[int64][]int{}
	lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
	for i, at := range ats {
		k := at.Unix()
		wanted[k] = append(wanted[k], i)
		lo, hi = min(lo, k), max(hi, k)
	}
	if hi < math.MaxInt64 {
		hi++
	}
	l := layoutFor(series, lo, hi, phone)
	l.skip(EventSeries{ExDates: series.ExDates})
	mark := func(start int64) {
		if !l.excluded[start] {
			for _, i := range wanted[start] {
				is[i] = true
			}
		}
	}
	whole, reached := true, int64(math.MinInt64)
	if series.Base != nil {
		if sh, ok := newShape(*series.Base, l.book); ok {
			if series.Rule != nil {
				whole = l.walk(*series.Rule, sh, func(w wallTime) bool {
					start := sh.occurrenceStart(w, sh.clock)
					mark(start)
					reached = max(reached, start)
					return true
				})
			} else {
				mark(sh.occurrenceStart(sh.start, sh.clock))
			}
			for _, r := range series.RDates[:min(len(series.RDates), listCap)] {
				if w, clock, ok := l.book.locate(r); ok {
					mark(sh.occurrenceStart(w, clock))
				}
			}
		}
	}
	for i, at := range ats {
		known[i] = whole || at.Unix() <= reached
	}
	return is, known
}

// layoutFor is an empty layout of the window [lo, hi), with the clocks of the series' zones over
// the years it spans.
func layoutFor(series EventSeries, lo, hi int64, phone *time.Location) *layout {
	firstYear := minYear
	if w, ok := wallAt(lo, 0); ok {
		firstYear = w.date().year
	}
	lastYear := maxYear
	if w, ok := wallAt(hi, 0); ok {
		lastYear = w.date().year
	}
	lastYear = max(lastYear, firstYear)
	zlo, zhi := zoneYears(series, firstYear-1, lastYear+1)
	return newLayout(lo, hi, newClockBook(phone, series.Zones, zlo, zhi))
}

// RangeHolding is the override for this and later occurrences whose segment holds the series'
// occurrence at recurrenceID: the last one before it. False when none does, or when the
// occurrence has its own override.
func RangeHolding(recurrenceID EventTime, series EventSeries, phone *time.Location) (EventOverride, bool) {
	year := wallYearOr(recurrenceID)
	lo, hi := zoneYears(series, year-1, year+1)
	l := newLayout(distantPast, distantFuture, newClockBook(phone, series.Zones, lo, hi))
	l.skip(series)
	key, ok := l.key(recurrenceID)
	if !ok {
		return EventOverride{}, false
	}
	if _, own := l.overrides[key]; own {
		return EventOverride{}, false
	}
	seg, ok := l.segmentAfter(key)
	if !ok {
		return EventOverride{}, false
	}
	return seg.override, true
}

// OwnOverride is the occurrence at recurrenceID as an override of its own, for a change to it
// alone: the override it has, else the details it is laid out with (the series event's, or the
// range's that holds it) at its own times, of the kind of time those details start with. False
// when the series has no event to lay it out from.
func OwnOverride(recurrenceID EventTime, series EventSeries, phone *time.Location) (EventOverride, bool) {
	for _, kept := range series.Overrides {
		if kept.RecurrenceID == recurrenceID {
			return EventOverride{RecurrenceID: recurrenceID, Details: kept.Details}, true
		}
	}
	if series.Base == nil {
		return EventOverride{}, false
	}
	base := *series.Base
	year := wallYearOr(recurrenceID)
	l := newLayout(distantPast, distantFuture, newClockBook(phone, series.Zones, year-1, year+1))
	l.skip(series)
	key, ok := l.key(recurrenceID)
	if !ok {
		return EventOverride{}, false
	}
	if seg, ok := l.segmentAfter(key); ok {
		details, ok := seg.details(key)
		return EventOverride{RecurrenceID: recurrenceID, Details: details}, ok
	}
	sh, ok := newShape(base, l.book)
	if !ok {
		return EventOverride{}, false
	}
	wall, ok := sh.clock.wall(key)
	if !ok {
		return EventOverride{}, false
	}
	start, ok1 := base.Start.at(wall, sh.clock)
	end, ok2 := base.Start.at(wall.add(sh.length), sh.clock)
	if !ok1 || !ok2 {
		return EventOverride{}, false
	}
	details := base
	details.Start, details.End = start, end
	return EventOverride{RecurrenceID: recurrenceID, Details: details}, true
}

// RangeAfter is, when the occurrence at recurrenceID is the start of a range
// (RANGE=THISANDFUTURE) and changes or goes alone, the range that carries on for the later ones:
// at the series' next occurrence (by its rule and RDATEs, not excluded and without an override
// of its own), with the range's details at the range's shift and length. False when that
// occurrence starts no range or the series has no next one.
func RangeAfter(recurrenceID EventTime, series EventSeries, phone *time.Location) (EventOverride, bool) {
	if series.Base == nil {
		return EventOverride{}, false
	}
	year := wallYearOr(recurrenceID)
	lo, hi := zoneYears(series, year-1, year+11)
	l := newLayout(distantPast, distantFuture, newClockBook(phone, series.Zones, lo, hi))
	l.skip(series)
	key, ok := l.key(recurrenceID)
	if !ok {
		return EventOverride{}, false
	}
	if o, ok := l.overrides[key]; !ok || !o.ThisAndFuture {
		return EventOverride{}, false
	}
	i := slices.IndexFunc(l.segments, func(s segment) bool { return s.key == key })
	if i < 0 {
		return EventOverride{}, false
	}
	nextID, nextAt, ok := l.next(key, *series.Base, series)
	if !ok {
		return EventOverride{}, false
	}
	details, ok := l.segments[i].details(nextAt)
	if !ok {
		return EventOverride{}, false
	}
	return EventOverride{RecurrenceID: nextID, Details: details, ThisAndFuture: true}, true
}

func wallYearOr(t EventTime) int {
	if y, ok := t.wallYear(); ok {
		return y
	}
	return minYear
}

// zoneYears is the years whose VTIMEZONE onsets a call needs: the years asked for, widened to
// the series' start and its overrides' RECURRENCE-IDs and starts, but never more than yearReach
// years beyond them.
func zoneYears(series EventSeries, lo, hi int) (int, int) {
	var times []EventTime
	if series.Base != nil {
		times = append(times, series.Base.Start)
	}
	for _, o := range series.Overrides[:min(len(series.Overrides), listCap)] {
		times = append(times, o.RecurrenceID, o.Details.Start)
	}
	yMin, yMax, seen := 0, 0, false
	for _, t := range times {
		if y, ok := t.wallYear(); ok {
			if !seen || y < yMin {
				yMin = y
			}
			if !seen || y > yMax {
				yMax = y
			}
			seen = true
		}
	}
	if !seen {
		yMin, yMax = lo, hi
	}
	lower := max(min(lo, yMin-1), lo-yearReach)
	upper := min(max(hi, yMax+1), hi+yearReach)
	return lower, max(upper, lower)
}

// layout is the work of one Occurrences call.
type layout struct {
	from, to int64
	book     *clockBook
	excluded map[int64]bool
	// overrides is one override per RECURRENCE-ID: the highest SEQUENCE, and on a tie the later
	// one.
	overrides map[int64]EventOverride
	// segments is the THISANDFUTURE overrides by their occurrence's identity, earliest first.
	segments []segment
	seen     map[int64]bool
	found    []Occurrence
}

func newLayout(from, to int64, book *clockBook) *layout {
	return &layout{from: from, to: to, book: book, excluded: map[int64]bool{}, overrides: map[int64]EventOverride{},
		seen: map[int64]bool{}}
}

func (l *layout) isFull() bool { return len(l.found) >= OccurrenceCap }

// key is an instance's identity: its instant, whole seconds.
func (l *layout) key(t EventTime) (int64, bool) {
	wall, clock, ok := l.book.locate(t)
	if !ok {
		return 0, false
	}
	return clock.instant(wall), true
}

func (l *layout) skip(series EventSeries) {
	for _, t := range series.ExDates[:min(len(series.ExDates), listCap)] {
		if key, ok := l.key(t); ok {
			l.excluded[key] = true
		}
	}
	for _, o := range series.Overrides[:min(len(series.Overrides), listCap)] {
		key, ok := l.key(o.RecurrenceID)
		if !ok {
			continue
		}
		if kept, ok := l.overrides[key]; ok && kept.Details.Sequence > o.Details.Sequence {
			continue
		}
		l.overrides[key] = o
	}
	for key, o := range l.overrides {
		if !o.ThisAndFuture {
			continue
		}
		if seg, ok := newSegment(key, o, l.book); ok {
			l.segments = append(l.segments, seg)
		}
	}
	slices.SortFunc(l.segments, func(a, b segment) int { return cmp.Compare(a.key, b.key) })
}

// segmentAfter is the segment an instance of the series event at key falls in: the last range
// that starts before it.
func (l *layout) segmentAfter(key int64) (segment, bool) {
	i, _ := slices.BinarySearchFunc(l.segments, key, func(s segment, k int64) int {
		if s.key < k {
			return -1
		}
		return 1
	})
	if i == 0 {
		return segment{}, false
	}
	return l.segments[i-1], true
}

// reach is how far, in seconds, the segments move instances earlier and later, and their
// longest length.
func (l *layout) reach() (earlier, later int) {
	for _, s := range l.segments {
		earlier = max(earlier, -s.shift)
		later = max(later, max(s.shift, 0)+s.shape.length)
	}
	return earlier, later
}

// next is the series event's first instance after key that is not excluded and has no override
// of its own, inside the segment of the range at key: before the next range begins.
func (l *layout) next(key int64, base EventDetails, series EventSeries) (EventTime, int64, bool) {
	sh, ok := newShape(base, l.book)
	if !ok {
		return EventTime{}, 0, false
	}
	limit, hasLimit := int64(0), false
	for _, s := range l.segments {
		if s.key > key {
			limit, hasLimit = s.key, true
			break
		}
	}
	var bestID EventTime
	var bestAt int64
	found := false
	candidate := func(w wallTime, clock zoneClock, id EventTime) bool {
		start := sh.occurrenceStart(w, clock)
		if start <= key || (hasLimit && start >= limit) || l.excluded[start] {
			return false
		}
		if _, own := l.overrides[start]; own {
			return false
		}
		if !found || start < bestAt {
			bestID, bestAt, found = id, start, true
		}
		return true
	}
	if series.Rule != nil {
		until := l.untilWall(series.Rule.Until, sh.clock)
		const slack = 2 * secondsPerDay
		var skipTo *wallTime
		if w, ok := sh.clock.wall(key); ok {
			w = w.add(-slack)
			skipTo = &w
		}
		// Wall times run with instants but for a clock change, so the slack covers it at the far
		// end too.
		stopAfter := wallTime(math.MaxInt / 2)
		if hasLimit {
			if w, ok := sh.clock.wall(limit); ok {
				stopAfter = w.add(slack)
			}
		}
		budget := expanderBudget
		newRuleExpander(*series.Rule, sh.start, sh.isDate).expand(until, stopAfter, skipTo, &budget, func(w wallTime) bool {
			if skipTo != nil && w < *skipTo {
				return true
			}
			return !candidate(w, sh.clock, base.Start.moved(w))
		})
	}
	for _, r := range series.RDates[:min(len(series.RDates), listCap)] {
		if w, clock, ok := l.book.locate(r); ok {
			candidate(w, clock, r)
		}
	}
	return bestID, bestAt, found
}

func (l *layout) addSeriesEvent(base EventDetails, series EventSeries) {
	sh, ok := newShape(base, l.book)
	if !ok {
		return
	}
	recurs := series.Rule != nil || len(series.RDates) > 0
	if series.Rule != nil {
		l.expand(*series.Rule, sh, base)
	} else {
		var id *EventTime
		if recurs {
			id = ptrTo(base.Start)
		}
		l.offer(sh.start, sh.clock, sh, base, id)
	}
	for _, r := range series.RDates[:min(len(series.RDates), listCap)] {
		if l.isFull() {
			break
		}
		counted("rdate", 1)
		if w, clock, ok := l.book.locate(r); ok {
			l.offer(w, clock, sh, base, ptrTo(r))
		}
	}
}

func (l *layout) expand(rule RecurrenceRule, sh shape, base EventDetails) {
	l.walk(rule, sh, func(w wallTime) bool { return l.offer(w, sh.clock, sh, base, ptrTo(base.Start.moved(w))) })
}

// walk gives emit the rule's instances as wall times of the series' clock, in order, from near
// the window to just past it, until emit returns false; false when the budget of work ran out
// first.
func (l *layout) walk(rule RecurrenceRule, sh shape, emit func(wallTime) bool) bool {
	const slack = 2 * secondsPerDay
	earlier, later := l.reach()
	stopAfter, ok := wallAt(l.to, slack+earlier)
	if !ok {
		stopAfter = wallTime(math.MaxInt / 2)
	}
	var skipTo *wallTime
	if w, ok := wallAt(l.from, -slack-later); ok {
		w = w.add(-sh.length)
		skipTo = &w
	}
	until := l.untilWall(rule.Until, sh.clock)
	budget := expanderBudget
	newRuleExpander(rule, sh.start, sh.isDate).expand(until, stopAfter, skipTo, &budget, func(w wallTime) bool {
		// Instances counted toward COUNT long before the window need no instant.
		if skipTo != nil && w < *skipTo {
			return true
		}
		return emit(w)
	})
	return budget > 0
}

// untilWall is UNTIL as a wall time of the series' clock; a date includes its whole day.
func (l *layout) untilWall(until *EventTime, clock zoneClock) *wallTime {
	if until == nil {
		return nil
	}
	switch until.Kind {
	case TimeDate:
		if w, ok := newWall(until.Wall.Year, until.Wall.Month, until.Wall.Day, 23, 59, 59); ok {
			return &w
		}
	case TimeFloating:
		if w, ok := wallOf(until.Wall); ok {
			return &w
		}
	default:
		if wall, own, ok := l.book.locate(*until); ok {
			if w, ok := clock.wall(own.instant(wall)); ok {
				return &w
			}
		}
	}
	return nil
}

// offer adds one instance of the series event unless it is a duplicate, excluded, overridden
// or outside the window; inside a segment it takes the segment's details, length and shift. It
// returns false once the window is full.
func (l *layout) offer(w wallTime, clock zoneClock, sh shape, details EventDetails, recurrenceID *EventTime) bool {
	o := sh.occurrence(w, clock, details, recurrenceID)
	key := o.Start.Unix()
	if l.seen[key] || l.excluded[key] {
		return !l.isFull()
	}
	l.seen[key] = true
	if _, own := l.overrides[key]; own {
		return !l.isFull()
	}
	seg, ok := l.segmentAfter(key)
	if !ok {
		if l.overlaps(o) {
			l.found = append(l.found, o)
		}
		return !l.isFull()
	}
	if seg.override.Details.Status == StatusCancelled {
		return !l.isFull()
	}
	if moved, ok := seg.moved(key, recurrenceID); ok && l.overlaps(moved) {
		l.found = append(l.found, moved)
	}
	return !l.isFull()
}

// add adds an overridden occurrence at its own times.
func (l *layout) add(details EventDetails, recurrenceID EventTime) {
	if l.isFull() {
		return
	}
	sh, ok := newShape(details, l.book)
	if !ok {
		return
	}
	if o := sh.occurrence(sh.start, sh.clock, details, ptrTo(recurrenceID)); l.overlaps(o) {
		l.found = append(l.found, o)
	}
}

func (l *layout) overlaps(o Occurrence) bool {
	start, end := o.Start.Unix(), o.End.Unix()
	if end <= start {
		return start >= l.from && start < l.to
	}
	return start < l.to && end > l.from
}

// segment is an override for its occurrence and every later one, and the shift in wall time it
// gives them.
type segment struct {
	key      int64
	override EventOverride
	shape    shape
	// shift is the override's start less its RECURRENCE-ID, as wall times of the override's
	// clock.
	shift int
}

func newSegment(key int64, o EventOverride, book *clockBook) (segment, bool) {
	sh, ok := newShape(o.Details, book)
	if !ok {
		return segment{}, false
	}
	wall, clock, ok := book.locate(o.RecurrenceID)
	if !ok {
		return segment{}, false
	}
	from, ok := sh.clock.wall(clock.instant(wall))
	if !ok {
		return segment{}, false
	}
	shift := min(max(int(sh.start)-int(from), -maxShapeLength), maxShapeLength)
	return segment{key: key, override: o, shape: sh, shift: shift}, true
}

// details is the range's details for the instance of the series event that starts at instant:
// its start shifted, its end the range's length later, both the kind of time the range's start
// is.
func (s segment) details(instant int64) (EventDetails, bool) {
	wall, ok := s.shape.clock.wall(instant)
	if !ok {
		return EventDetails{}, false
	}
	shifted := wall.add(s.shift)
	start, ok1 := s.override.Details.Start.at(shifted, s.shape.clock)
	end, ok2 := s.override.Details.Start.at(shifted.add(s.shape.length), s.shape.clock)
	if !ok1 || !ok2 {
		return EventDetails{}, false
	}
	d := s.override.Details
	d.Start, d.End = start, end
	return d, true
}

// moved is an instance of the series event, starting at instant, as this segment has it.
func (s segment) moved(instant int64, recurrenceID *EventTime) (Occurrence, bool) {
	wall, ok := s.shape.clock.wall(instant)
	if !ok {
		return Occurrence{}, false
	}
	return s.shape.occurrence(wall.add(s.shift), s.shape.clock, s.override.Details, recurrenceID), true
}

// maxShapeLength is the longest an event lasts, ten years.
const maxShapeLength = 3_660 * secondsPerDay

// shape is an event's start, clock and length, from which each instance's times follow.
type shape struct {
	start  wallTime
	clock  zoneClock
	phone  zoneClock
	isDate bool
	// length is seconds for a timed event, whole days (as seconds) for an all-day one.
	length int
}

func newShape(d EventDetails, book *clockBook) (shape, bool) {
	start, clock, ok := book.locate(d.Start)
	if !ok {
		return shape{}, false
	}
	sh := shape{start: start, clock: clock, phone: book.phoneClockOf, isDate: d.Start.IsDate()}
	endWall, endClock, hasEnd := book.locate(d.End)
	if sh.isDate {
		days := 1
		if hasEnd {
			days = endWall.dayNumber() - start.dayNumber()
		}
		sh.length = min(max(days, 1), maxShapeLength/secondsPerDay) * secondsPerDay
	} else {
		seconds := int64(0)
		if hasEnd {
			seconds = endClock.instant(endWall) - clock.instant(start)
		}
		sh.length = int(min(max(seconds, 0), maxShapeLength))
	}
	return sh, true
}

// occurrenceStart is the instant an instance at a wall time of clock starts.
func (sh shape) occurrenceStart(w wallTime, clock zoneClock) int64 {
	if !sh.isDate {
		return clock.instant(w)
	}
	return sh.phone.instant(wallTime(w.dayNumber() * secondsPerDay))
}

func (sh shape) occurrence(w wallTime, clock zoneClock, details EventDetails, recurrenceID *EventTime) Occurrence {
	if !sh.isDate {
		begins := clock.instant(w)
		return Occurrence{RecurrenceID: recurrenceID, Details: details, Start: time.Unix(begins, 0).UTC(),
			End: time.Unix(begins+int64(sh.length), 0).UTC()}
	}
	first := wallTime(w.dayNumber() * secondsPerDay)
	last := first.add(sh.length)
	return Occurrence{RecurrenceID: recurrenceID, Details: details,
		Start: time.Unix(sh.phone.instant(first), 0).UTC(), End: time.Unix(sh.phone.instant(last), 0).UTC(),
		AllDayStart: first.date().yyyymmdd(), AllDayEnd: last.date().yyyymmdd()}
}
