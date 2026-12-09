// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // every system knows the same zones, Windows too
)

// zoneClock turns wall times of one zone into instants (seconds since 1970) and back: a
// system zone, or a VTIMEZONE's table.
type zoneClock struct {
	loc   *time.Location
	table *rulesTable
}

var utcClock = zoneClock{loc: time.UTC}

func offsetIn(loc *time.Location, instant int64) int {
	_, offset := time.Unix(instant, 0).In(loc).Zone()
	return offset
}

// instant is when a wall time happens. A nonexistent wall time (a spring gap) moves forward by
// the gap; an ambiguous one takes the first.
func (c zoneClock) instant(w wallTime) int64 {
	if c.table != nil {
		return int64(int(w) - c.table.offsetAtWall(w))
	}
	before := offsetIn(c.loc, int64(int(w)-secondsPerDay))
	after := offsetIn(c.loc, int64(int(w)+secondsPerDay))
	best, found := 0, false
	for _, o := range []int{before, after} {
		if offsetIn(c.loc, int64(int(w)-o)) == o && (!found || o > best) {
			best, found = o, true
		}
	}
	if !found {
		return int64(int(w) - before)
	}
	return int64(int(w) - best)
}

func (c zoneClock) wall(instant int64) (wallTime, bool) {
	if instant >= maxInterval || instant <= -maxInterval {
		return 0, false
	}
	if c.table != nil {
		return wallAt(instant, c.table.offsetAtInstant(instant))
	}
	return wallAt(instant, offsetIn(c.loc, instant))
}

// rulesTable is a VTIMEZONE's onsets in the years asked for, expanded once, as wall time → UTC
// offset. Before the first onset the earliest observance's TZOFFSETFROM holds.
type rulesTable struct {
	onsets []onset
	// byInstant is the same onsets in order of their instants.
	byInstant     []onset
	initialOffset int
}

type onset struct {
	wall     wallTime
	from, to int
}

// instant is the onset's instant: its wall time read with the offset before the change.
func (o onset) instant() int64 { return int64(int(o.wall) - o.from) }

const (
	onsetCap = 1_000
	// UTC offsets are clamped to ±18 hours.
	maxOffset = 64_800
)

func clampOffset(o int) int { return min(max(o, -maxOffset), maxOffset) }

func newRulesTable(rules ZoneRules, firstYear, lastYear int) *rulesTable {
	first, hasFirst := newWall(min(max(firstYear, 1), maxYear), 1, 1, 0, 0, 0)
	horizon, ok := newWall(min(max(lastYear, 1), maxYear), 12, 31, 23, 59, 59)
	if !ok {
		horizon = 0
	}
	var found []onset
	for _, observance := range rules.Observances[:min(len(rules.Observances), 64)] {
		from := clampOffset(observance.OffsetFrom)
		to := clampOffset(observance.OffsetTo)
		var skipTo *wallTime
		if hasFirst {
			skipTo = &first
		}
		for _, w := range onsetsOf(observance, from, skipTo, horizon) {
			found = append(found, onset{wall: w, from: from, to: to})
		}
	}
	slices.SortStableFunc(found, func(a, b onset) int { return int(a.wall) - int(b.wall) })
	byInstant := slices.Clone(found)
	slices.SortStableFunc(byInstant, func(a, b onset) int { return int(a.instant() - b.instant()) })
	t := &rulesTable{onsets: found, byInstant: byInstant}
	if len(found) > 0 {
		t.initialOffset = found[0].from
	}
	return t
}

// offsetAtWall is the offset of the latest onset at or before a wall time. A wall time in the
// gap an onset skips (when the clock springs forward) keeps the offset before it, so it moves
// forward by the gap.
func (t *rulesTable) offsetAtWall(w wallTime) int {
	i, _ := slices.BinarySearchFunc(t.onsets, w, func(o onset, w wallTime) int {
		if o.wall <= w {
			return -1
		}
		return 1
	})
	if i == 0 {
		return t.initialOffset
	}
	o := t.onsets[i-1]
	if o.to > o.from && int(w) < int(o.wall)+(o.to-o.from) {
		return o.from
	}
	return o.to
}

// offsetAtInstant is the offset in force at an instant: that of the latest onset at or before it.
func (t *rulesTable) offsetAtInstant(instant int64) int {
	i, _ := slices.BinarySearchFunc(t.byInstant, instant, func(o onset, at int64) int {
		if o.instant() <= at {
			return -1
		}
		return 1
	})
	if i == 0 {
		return t.initialOffset
	}
	return t.byInstant[i-1].to
}

// onsetsOf is an observance's onsets up to horizon; a rule without COUNT starts expanding near
// first.
func onsetsOf(observance Observance, offsetFrom int, first *wallTime, horizon wallTime) []wallTime {
	start, ok := wallOf(observance.Start)
	if !ok {
		return nil
	}
	walls := []wallTime{start}
	for _, r := range observance.RDates[:min(len(observance.RDates), onsetCap)] {
		if w, ok := wallOf(r); ok {
			walls = append(walls, w)
		}
	}
	if observance.Rule != nil {
		var until *wallTime
		if observance.Rule.Until != nil {
			if w, ok := untilWallAtOffset(*observance.Rule.Until, offsetFrom); ok {
				until = &w
			}
		}
		budget := expanderBudget
		newRuleExpander(*observance.Rule, start, false).expand(until, horizon, first, &budget, func(w wallTime) bool {
			walls = append(walls, w)
			return len(walls) < onsetCap
		})
	}
	return slices.DeleteFunc(walls, func(w wallTime) bool { return w > horizon })
}

func untilWallAtOffset(t EventTime, offset int) (wallTime, bool) {
	switch t.Kind {
	case TimeDate:
		return newWall(t.Wall.Year, t.Wall.Month, t.Wall.Day, 23, 59, 59)
	case TimeFloating, TimeZoned:
		return wallOf(t.Wall)
	default:
		return wallAt(t.UTC, offset)
	}
}

// clockBook finds the clock of each EventTime in a series, building each VTIMEZONE's table once.
type clockBook struct {
	phone        *time.Location
	zones        map[string]ZoneRules
	first, last  int
	tables       map[string]zoneClock
	phoneClockOf zoneClock
}

// newClockBook bounds the VTIMEZONE onsets expanded to the years first...last.
func newClockBook(phone *time.Location, zones map[string]ZoneRules, first, last int) *clockBook {
	if phone == nil {
		phone = time.UTC
	}
	return &clockBook{phone: phone, zones: zones, first: first, last: last, tables: map[string]zoneClock{},
		phoneClockOf: zoneClock{loc: phone}}
}

// locate is the wall time and clock of a time; false when it is not a valid date.
func (b *clockBook) locate(t EventTime) (wallTime, zoneClock, bool) {
	switch t.Kind {
	case TimeDate:
		w, ok := newWall(t.Wall.Year, t.Wall.Month, t.Wall.Day, 0, 0, 0)
		return w, b.phoneClockOf, ok
	case TimeFloating:
		w, ok := wallOf(t.Wall)
		return w, b.phoneClockOf, ok
	case TimeZoned:
		w, ok := wallOf(t.Wall)
		if !ok {
			return 0, zoneClock{}, false
		}
		return w, b.clock(t.Zone), true
	case TimeUTC:
		w, ok := wallAt(t.UTC, 0)
		return w, utcClock, ok
	}
	return 0, zoneClock{}, false
}

func (b *clockBook) clock(zone string) zoneClock {
	if known, ok := b.tables[zone]; ok {
		return known
	}
	var clock zoneClock
	switch resolved := ResolveZone(zone, b.zones); resolved.Kind {
	case ZoneIANA:
		loc, ok := loadZone(resolved.IANA)
		if !ok {
			loc = b.phone
		}
		clock = zoneClock{loc: loc}
	case ZoneRulesKind:
		clock = zoneClock{table: newRulesTable(*resolved.Rules, b.first, b.last)}
	default:
		clock = b.phoneClockOf
	}
	if len(b.tables) < 64 {
		b.tables[zone] = clock
	}
	return clock
}

// The zones loaded, by name; a name that loads no zone is kept as nil. Capped, because names
// come from hostile calendars.
var (
	zoneCache   sync.Map
	zoneCacheN  int
	zoneCacheMu sync.Mutex
)

const zoneCacheCap = 1_024

// loadZone is the system zone of an IANA id. The empty name and "Local", which Go reads as UTC
// and the computer's own zone, name none.
func loadZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" || len(name) > 128 || strings.ContainsAny(name, "\\\x00") {
		return nil, false
	}
	if cached, ok := zoneCache.Load(name); ok {
		loc, _ := cached.(*time.Location)
		return loc, loc != nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = nil
	}
	zoneCacheMu.Lock()
	if zoneCacheN < zoneCacheCap {
		if _, loaded := zoneCache.LoadOrStore(name, loc); !loaded {
			zoneCacheN++
		}
	}
	zoneCacheMu.Unlock()
	return loc, loc != nil
}
