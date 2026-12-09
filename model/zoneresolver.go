// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// ZoneRules is a VTIMEZONE, as the sync maps it.
type ZoneRules struct {
	Observances []Observance `json:"observances"`
}

// Observance is one STANDARD or DAYLIGHT block of a VTIMEZONE.
type Observance struct {
	IsDaylight bool `json:"isDaylight"`
	// Start is DTSTART: local wall time in OffsetFrom.
	Start CivilTime `json:"start"`
	// OffsetFrom and OffsetTo are TZOFFSETFROM and TZOFFSETTO, in seconds east of UTC.
	OffsetFrom int             `json:"offsetFrom"`
	OffsetTo   int             `json:"offsetTo"`
	Rule       *RecurrenceRule `json:"rule,omitempty"`
	RDates     []CivilTime     `json:"rdates,omitempty"`
}

// ZoneKind is how a TZID resolved.
type ZoneKind int

// The ways a TZID resolves.
const (
	// ZoneFloating: nothing knows the zone, so its times follow the phone.
	ZoneFloating ZoneKind = iota
	// ZoneIANA: a zone the system knows, by its IANA id.
	ZoneIANA
	// ZoneRulesKind: the calendar object's own VTIMEZONE.
	ZoneRulesKind
)

// ResolvedZone is what a TZID names.
type ResolvedZone struct {
	Kind  ZoneKind
	IANA  string
	Rules *ZoneRules
}

// ResolveZone is the zone a TZID names: an IANA id the system knows; else a Windows zone name
// (CLDR's table); else the calendar object's own VTIMEZONE; else floating, never UTC.
func ResolveZone(tzid string, given map[string]ZoneRules) ResolvedZone {
	if len(tzid) <= 128 {
		if _, ok := loadZone(tzid); ok {
			return ResolvedZone{Kind: ZoneIANA, IANA: tzid}
		}
		if iana, ok := windowsZones[tzid]; ok {
			return ResolvedZone{Kind: ZoneIANA, IANA: iana}
		}
	}
	if rules, ok := given[tzid]; ok {
		return ResolvedZone{Kind: ZoneRulesKind, Rules: &rules}
	}
	return ResolvedZone{Kind: ZoneFloating}
}

// WindowsName is the Windows name of an IANA zone, for writing to Exchange: the one CLDR gives
// its territory, else the first name (alphabetically) whose zone keeps the same clock through
// 2025 to 2027. False for a zone the system does not know, or one no Windows zone matches.
func WindowsName(iana string) (string, bool) {
	if named, ok := windowsTerritories[iana]; ok {
		return named, true
	}
	clocks := windowsClocks()
	if named, ok := clocks.reverse[iana]; ok {
		return named, true
	}
	loc, ok := loadZone(iana)
	if !ok {
		return "", false
	}
	offsets := sampleOffsets(loc)
	for _, name := range clocks.names {
		if slices.Equal(clocks.offsets[name], offsets) {
			return name, true
		}
	}
	return "", false
}

// windowsClockTable is the Windows names in order, each one's clock through 2025 to 2027, and
// the IANA ids back to the first name (alphabetically) where several map to one id.
type windowsClockTable struct {
	names   []string
	offsets map[string][]int
	reverse map[string]string
}

var windowsClocks = sync.OnceValue(func() windowsClockTable {
	t := windowsClockTable{offsets: map[string][]int{}, reverse: map[string]string{}}
	for name := range windowsZones {
		t.names = append(t.names, name)
	}
	slices.Sort(t.names)
	for _, name := range t.names {
		iana := windowsZones[name]
		if _, ok := t.reverse[iana]; !ok {
			t.reverse[iana] = name
		}
		if loc, ok := loadZone(iana); ok {
			t.offsets[name] = sampleOffsets(loc)
		}
	}
	return t
})

// sampleOffsets is a zone's UTC offset each week from 2025 to 2027.
func sampleOffsets(loc *time.Location) []int {
	var out []int
	for at := int64(1_735_689_600); at < 1_830_297_600; at += 7 * secondsPerDay {
		counted("sample", 1)
		out = append(out, offsetIn(loc, at))
	}
	return out
}

// maxMatchTZID bounds the TZID whose tail MatchZone tries as an IANA id.
const maxMatchTZID = 256

// MatchZone is the IANA zone that keeps a VTIMEZONE's clock in the years around year: offset by
// offset each week and at each of its changes. The zone its TZID ends with comes first
// (/example.org/tzone/Europe/Berlin), then the zones of the Windows table, by Windows name. False
// when none keeps it.
func MatchZone(tzid string, rules ZoneRules, year int) (string, bool) {
	if !validYear(year) || len(rules.Observances) == 0 {
		return "", false
	}
	lo, hi := max(year-1, minYear), min(year+1, maxYear)
	table := newRulesTable(rules, lo, hi)
	first, ok := newWall(lo, 1, 1, 0, 0, 0)
	last, ok2 := newWall(hi, 12, 31, 23, 59, 59)
	if !ok || !ok2 {
		return "", false
	}
	var instants []int64
	for at := int64(first); at <= int64(last); at += 7 * secondsPerDay {
		instants = append(instants, at)
	}
	for _, o := range table.byInstant[:min(len(table.byInstant), onsetCap)] {
		// A VTIMEZONE's own DTSTARTs fall in years before those compared.
		if at := o.instant(); at > int64(first) && at <= int64(last) {
			instants = append(instants, at-1, at)
		}
	}
	want := make([]int, len(instants))
	for i, at := range instants {
		want[i] = table.offsetAtInstant(at)
	}
	keeps := func(name string) bool {
		loc, ok := loadZone(name)
		if !ok {
			return false
		}
		for i, at := range instants {
			if offsetIn(loc, at) != want[i] {
				return false
			}
		}
		return true
	}
	if len(tzid) <= maxMatchTZID {
		parts := strings.Split(tzid, "/")
		for n := min(3, len(parts)); n >= 1; n-- {
			if name := strings.Join(parts[len(parts)-n:], "/"); keeps(name) {
				return name, true
			}
		}
	}
	for _, name := range windowsClocks().names {
		if iana := windowsZones[name]; keeps(iana) {
			return iana, true
		}
	}
	return "", false
}

// ZonedAt is an instant as a wall time in a zone: an IANA id, a Windows name or one of zones (the
// object's VTIMEZONEs), kept by that name; false for a zone none of them knows, or an instant
// outside years 1...9999.
func ZonedAt(at time.Time, zone string, zones map[string]ZoneRules) (EventTime, bool) {
	if ResolveZone(zone, zones).Kind == ZoneFloating {
		return EventTime{}, false
	}
	year := at.UTC().Year()
	if !validYear(year) {
		return EventTime{}, false
	}
	book := newClockBook(time.UTC, zones, max(year-1, minYear), min(year+1, maxYear))
	w, ok := book.clock(zone).wall(at.Unix())
	if !ok || !validYear(w.date().year) {
		return EventTime{}, false
	}
	return Zoned(w.civil(), zone), true
}
