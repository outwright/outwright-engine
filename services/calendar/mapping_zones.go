// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// zoneCap is the VTIMEZONEs, and the observances of each, read per calendar object.
const zoneCap = 64

// Zones is the calendar object's VTIMEZONEs by TZID. An observance that can't be read is left
// out, and a zone without one.
func Zones(c ical.Component) map[string]model.ZoneRules {
	zones := map[string]model.ZoneRules{}
	read := 0
	for _, zone := range c.Components {
		if zone.Name != "VTIMEZONE" {
			continue
		}
		if read++; read > zoneCap {
			break
		}
		tzid, ok := zone.First("TZID")
		if !ok || tzid.Value == "" {
			continue
		}
		if _, seen := zones[tzid.Value]; seen {
			continue
		}
		var observances []model.Observance
		for _, part := range zone.Components[:min(len(zone.Components), zoneCap)] {
			if o, ok := observanceOf(part); ok {
				observances = append(observances, o)
			}
		}
		if len(observances) > 0 {
			zones[tzid.Value] = model.ZoneRules{Observances: observances}
		}
	}
	return zones
}

func observanceOf(part ical.Component) (model.Observance, bool) {
	if part.Name != "STANDARD" && part.Name != "DAYLIGHT" {
		return model.Observance{}, false
	}
	startLine, ok1 := part.First("DTSTART")
	fromLine, ok2 := part.First("TZOFFSETFROM")
	toLine, ok3 := part.First("TZOFFSETTO")
	if !ok1 || !ok2 || !ok3 {
		return model.Observance{}, false
	}
	start, _, ok1 := dateTime(trimBlanks(startLine.Value))
	from, ok2 := offset(fromLine.Value)
	to, ok3 := offset(toLine.Value)
	if !ok1 || !ok2 || !ok3 {
		return model.Observance{}, false
	}
	o := model.Observance{IsDaylight: part.Name == "DAYLIGHT", Start: start, OffsetFrom: from, OffsetTo: to}
	if line, ok := part.First("RRULE"); ok {
		if rule, ok := model.ParseRule(line.Value); ok {
			o.Rule = &rule
		}
	}
	for _, line := range part.All("RDATE") {
		for i, v := range strings.Split(line.Value, ",") {
			if i == listCap {
				break
			}
			if w, _, ok := dateTime(trimBlanks(v)); ok {
				o.RDates = append(o.RDates, w)
			}
		}
	}
	return o, true
}

// The years before and after an event's year that a written VTIMEZONE covers.
const zoneYearsBefore, zoneYearsAfter = 1, 20

// zoneSource is what a VTIMEZONE is written from: a zone's offset and daylight time at an
// instant, and its next clock change after one.
type zoneSource struct {
	offset     func(time.Time) int
	isDaylight func(time.Time) bool
	next       func(time.Time) (time.Time, bool)
}

// systemSource is a system zone as a source: its changes are where its offset or its daylight
// time change.
func systemSource(loc *time.Location) zoneSource {
	offsetAt := func(at time.Time) int {
		_, seconds := at.In(loc).Zone()
		return seconds
	}
	return zoneSource{
		offset:     offsetAt,
		isDaylight: func(at time.Time) bool { return at.In(loc).IsDST() },
		next: func(at time.Time) (time.Time, bool) {
			cursor := at
			for range 128 {
				_, end := cursor.In(loc).ZoneBounds()
				if end.IsZero() {
					return time.Time{}, false
				}
				// Past the zone's table, Go ends a bound at the year's end, without a change, and near
				// it gives one that ends before the time asked: the next bound is an hour on.
				if !end.After(cursor) {
					cursor = cursor.Add(time.Hour)
					continue
				}
				before := end.Add(-time.Second)
				if offsetAt(before) != offsetAt(end) || before.In(loc).IsDST() != end.In(loc).IsDST() {
					return end, true
				}
				cursor = end
			}
			return time.Time{}, false
		},
	}
}

// VTimezone is a VTIMEZONE for a zone the system knows, from its clock changes in the years
// around year. Each kind of change (to daylight time, back) that falls on the same weekday, n-th
// or last of the same month, at the same local time, in every one of those years is written as a
// yearly rule; any other is written change by change (RDATE), so other years read right too. A
// zone without changes gets one STANDARD. False for a zone the system does not know.
func VTimezone(id string, year int) (ical.Component, bool) {
	loc, ok := systemZone(id)
	if !ok {
		return ical.Component{}, false
	}
	return vtimezoneFrom(id, year, systemSource(loc))
}

// clockChange is one clock change of a zone: what it changes from and to, and when on the clock
// before it.
type clockChange struct {
	daylight bool
	from, to int
	// local is the local time of the change, in the offset before it.
	local time.Time
}

type changeKind struct {
	daylight bool
	from, to int
}

func (c clockChange) kind() changeKind { return changeKind{c.daylight, c.from, c.to} }

func newClockChange(zone zoneSource, at time.Time) clockChange {
	from := zone.offset(at.Add(-time.Second))
	return clockChange{daylight: zone.isDaylight(at), from: from, to: zone.offset(at),
		local: at.UTC().Add(time.Duration(from) * time.Second)}
}

// ordinal is which of its weekday in the month it is: 1 to 5.
func (c clockChange) ordinal() int { return (c.local.Day()-1)/7 + 1 }

// isLast is whether it is the last of its weekday in the month.
func (c clockChange) isLast() bool {
	return c.local.Day()+7 > daysIn(c.local.Year(), int(c.local.Month()))
}

func vtimezoneFrom(id string, year int, zone zoneSource) (ical.Component, bool) {
	firstYear, lastYear := year-zoneYearsBefore, year+zoneYearsAfter
	if firstYear < 1 || lastYear > 9999 {
		return ical.Component{}, false
	}
	count := lastYear - firstYear + 1
	first := time.Date(firstYear, 1, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(lastYear+1, 1, 1, 0, 0, 0, 0, time.UTC)
	var changes []clockChange
	cursor := first
	for len(changes) < 4*count {
		next, ok := zone.next(cursor)
		if !ok || !next.After(cursor) || !next.Before(last) {
			break
		}
		changes = append(changes, newClockChange(zone, next))
		cursor = next
	}
	var kinds []changeKind
	for _, c := range changes {
		if !slices.Contains(kinds, c.kind()) {
			kinds = append(kinds, c.kind())
		}
	}
	var parts []ical.Component
	for _, kind := range kinds {
		var group []clockChange
		for _, c := range changes {
			if c.kind() == kind {
				group = append(group, c)
			}
		}
		parts = append(parts, observanceFor(group, yearlyRule(group, firstYear, count)))
	}
	if len(parts) == 0 {
		o := offsetText(zone.offset(first))
		parts = []ical.Component{{Name: "STANDARD", Properties: []ical.Property{
			ical.NewProperty("DTSTART", "19700101T000000"), ical.NewProperty("TZOFFSETFROM", o), ical.NewProperty("TZOFFSETTO", o),
		}}}
	}
	return ical.Component{Name: "VTIMEZONE", Properties: []ical.Property{ical.NewProperty("TZID", id)}, Components: parts}, true
}

var dayNames = []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}

// yearlyRule is the RRULE that names every change of the group, one a year in each of the count
// years from firstYear; empty when there is none.
func yearlyRule(group []clockChange, firstYear, count int) string {
	if len(group) != count {
		return ""
	}
	head := group[0].local
	for i, c := range group {
		l := c.local
		if l.Year() != firstYear+i || l.Month() != head.Month() || l.Weekday() != head.Weekday() ||
			l.Hour() != head.Hour() || l.Minute() != head.Minute() || l.Second() != head.Second() {
			return ""
		}
	}
	ordinal := group[0].ordinal()
	same, last := true, true
	for _, c := range group {
		same = same && c.ordinal() == ordinal
		last = last && c.isLast()
	}
	switch {
	case same:
	case last:
		ordinal = -1
	default:
		return ""
	}
	return "FREQ=YEARLY;BYMONTH=" + strconv.Itoa(int(head.Month())) + ";BYDAY=" + strconv.Itoa(ordinal) + dayNames[head.Weekday()]
}

// observanceFor is one kind of change as an observance: from its first change, by the rule, or
// listing the others.
func observanceFor(group []clockChange, rule string) ical.Component {
	first := group[0]
	properties := []ical.Property{
		ical.NewProperty("DTSTART", wallText(civilOf(first.local))),
		ical.NewProperty("TZOFFSETFROM", offsetText(first.from)),
		ical.NewProperty("TZOFFSETTO", offsetText(first.to)),
	}
	if rule != "" {
		properties = append(properties, ical.NewProperty("RRULE", rule))
	} else if len(group) > 1 {
		var dates []string
		for _, c := range group[1:] {
			dates = append(dates, wallText(civilOf(c.local)))
		}
		properties = append(properties, ical.NewProperty("RDATE", strings.Join(dates, ",")))
	}
	name := "STANDARD"
	if first.daylight {
		name = "DAYLIGHT"
	}
	return ical.Component{Name: name, Properties: properties}
}
