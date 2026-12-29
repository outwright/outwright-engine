// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Applying an iTIP message to the stored copy, and the owner's PARTSTAT.

// timing is the properties that, changed, make an update ask for the owner's answer again.
var timing = []string{"DTSTART", "DTEND", "DURATION", "RRULE", "RDATE", "EXDATE"}

func sameTiming(a, b Component) bool {
	for _, name := range timing {
		if !slices.EqualFunc(a.All(name), b.All(name), Property.Equal) {
			return false
		}
	}
	return true
}

// Applying is the stored copy after the message, without METHOD (a calendar resource carries
// none); stored is nil when nothing is stored.
//
// REQUEST and ADD: the message's VEVENTs replace the stored ones with the same RECURRENCE-ID or
// are added; the owner's PARTSTAT is kept when the timing is unchanged, else NEEDS-ACTION; the
// owner's VALARMs are kept. With nothing stored, the message's calendar with the owner's
// PARTSTAT as given or NEEDS-ACTION. CANCEL: the occurrence (or, without RECURRENCE-ID, every
// VEVENT) gets STATUS:CANCELLED. A REPLY changes nothing here.
func Applying(m ITIPMessage, stored *Component, own Own) Component {
	incoming := events(m.Calendar)
	base := m.Calendar
	if stored != nil {
		base = *stored
	}
	base = base.Replacing("METHOD")
	switch m.Method {
	case MethodRequest, MethodAdd:
		if stored == nil {
			fresh := base
			fresh.Components = slices.Clone(fresh.Components)
			for i, c := range fresh.Components {
				if c.Name == "VEVENT" {
					fresh.Components[i] = invited(c, own)
				}
			}
			return fresh
		}
		return updating(base, incoming, m.Calendar, own)
	case MethodCancel:
		return cancelling(base, incoming)
	}
	return base
}

func updating(stored Component, incoming []Component, zones Component, own Own) Component {
	result := stored
	result.Components = slices.Clone(stored.Components)
	for _, event := range incoming {
		p, hasID := event.First("RECURRENCE-ID")
		var id *Property
		if hasID {
			id = &p
		}
		if i := overrideIndex(result, id); i >= 0 {
			result.Components[i] = updated(event, result.Components[i], own)
		} else {
			result.Components = append(result.Components, invited(event, own))
		}
	}
	// A zone the update names and the stored copy lacks goes in before the events.
	have := map[string]bool{}
	for _, c := range result.Components {
		if id, ok := c.First("TZID"); c.Name == "VTIMEZONE" && ok {
			have[id.Value] = true
		}
	}
	var missing []Component
	for _, z := range zones.Components {
		if id, ok := z.First("TZID"); z.Name == "VTIMEZONE" && ok && !have[id.Value] {
			missing = append(missing, z)
		}
	}
	zoneEnd := slices.IndexFunc(result.Components, func(c Component) bool { return c.Name != "VTIMEZONE" })
	if zoneEnd < 0 {
		zoneEnd = len(result.Components)
	}
	result.Components = slices.Insert(result.Components, zoneEnd, missing...)
	return result
}

// ownAnswer is the owner's PARTSTAT on an event, as a token; empty for none.
func ownAnswer(event Component, own Own) string {
	for _, a := range event.All("ATTENDEE") {
		if isOwn(a, own) {
			if v, ok := a.LookupParam("PARTSTAT"); ok {
				return token(v)
			}
			return ""
		}
	}
	return ""
}

// updated is an update of old: the owner's answer kept unless the time moved, the owner's alarms
// kept. The update is the organiser's, so an answer not kept is asked again.
func updated(event, old Component, own Own) Component {
	result, kept := keepingAnswer(event, old, own)
	if !kept {
		result = withOwnPartstat(result, "NEEDS-ACTION", own, false)
	}
	return result
}

// keepingAnswer is event with old's alarms and, while its timing is old's, the owner's answer in
// old; kept is whether that answer was kept.
func keepingAnswer(event, old Component, own Own) (result Component, kept bool) {
	result = event
	if answered := ownAnswer(old, own); sameTiming(event, old) && answered != "" {
		result = withOwnPartstat(event, answered, own, answered != "NEEDS-ACTION")
		kept = true
	}
	result.Components = withAlarmsOf(event.Components, old)
	return result, kept
}

// withAlarmsOf is components without their VALARMs, and old's after them.
func withAlarmsOf(components []Component, old Component) []Component {
	out := slices.DeleteFunc(slices.Clone(components), func(c Component) bool { return c.Name == "VALARM" })
	for _, c := range old.Components {
		if c.Name == "VALARM" {
			out = append(out, c)
		}
	}
	return out
}

// invited is a VEVENT new to the calendar: the owner's PARTSTAT as given, or NEEDS-ACTION.
func invited(event Component, own Own) Component {
	for _, a := range event.All("ATTENDEE") {
		if isOwn(a, own) {
			if _, ok := a.LookupParam("PARTSTAT"); ok {
				return event
			}
			return withOwnPartstat(event, "NEEDS-ACTION", own, false)
		}
	}
	return event
}

func cancelling(stored Component, incoming []Component) Component {
	result := stored
	result.Components = slices.Clone(stored.Components)
	if slices.ContainsFunc(incoming, func(e Component) bool { return !hasProp(e, "RECURRENCE-ID") }) {
		for i, c := range result.Components {
			if c.Name == "VEVENT" {
				result.Components[i] = cancelled(c)
			}
		}
		return result
	}
	for _, e := range incoming {
		id, ok := e.First("RECURRENCE-ID")
		if !ok {
			continue
		}
		if i := overrideIndex(result, &id); i >= 0 {
			result.Components[i] = cancelled(result.Components[i])
		} else if series, ok := seriesEvent(result); ok {
			result.Components = append(result.Components, cancelled(occurrence(series, id)))
		}
	}
	return result
}

func cancelled(event Component) Component {
	return event.Replacing("STATUS", NewProperty("STATUS", "CANCELLED"))
}

// SettingPartstat is the calendar with the owner's PARTSTAT set to partstat (RSVP removed,
// SEQUENCE untouched): on the series, or on the override for recurrenceID, made from the series'
// occurrence when there is none.
func SettingPartstat(partstat string, calendar Component, own Own, recurrenceID *Property) Component {
	answer := token(partstat)
	if answer == "" {
		return calendar
	}
	result := calendar
	result.Components = slices.Clone(calendar.Components)
	if recurrenceID == nil {
		// The series; an invitation to occurrences only has no series, so each of them.
		_, hasBase := seriesEvent(calendar)
		for i, c := range result.Components {
			if c.Name == "VEVENT" && (!hasBase || !hasProp(c, "RECURRENCE-ID")) {
				result.Components[i] = withOwnPartstat(c, answer, own, true)
			}
		}
		return result
	}
	if i := overrideIndex(result, recurrenceID); i >= 0 {
		result.Components[i] = withOwnPartstat(result.Components[i], answer, own, true)
		return result
	}
	series, ok := seriesEvent(calendar)
	if !ok || !slices.ContainsFunc(series.All("ATTENDEE"), func(a Property) bool { return isOwn(a, own) }) {
		return calendar
	}
	result.Components = append(result.Components, withOwnPartstat(occurrence(series, *recurrenceID), answer, own, true))
	return result
}

// Joining is the calendar with guest an ATTENDEE (NEEDS-ACTION) where it is not one yet: on every
// VEVENT for the whole meeting (recurrenceID nil), else on the occurrence's override, made from
// the series when there is none. Someone the meeting was forwarded to joins it this way when they
// answer (RFC 5546 › 3.2.3); SettingPartstat then sets their answer.
func Joining(calendar Component, guest string, recurrenceID *Property) Component {
	who := address(guest)
	if who == "" {
		return calendar
	}
	line := NewProperty("ATTENDEE", "mailto:"+who, Parameter{Name: "PARTSTAT", Values: []string{"NEEDS-ACTION"}})
	join := func(e Component) Component {
		if slices.ContainsFunc(e.All("ATTENDEE"), func(a Property) bool { return address(a.Value) == who }) {
			return e
		}
		out := e
		out.Properties = append(slices.Clone(e.Properties), line)
		return out
	}
	result := calendar
	result.Components = slices.Clone(calendar.Components)
	if recurrenceID == nil {
		for i, c := range result.Components {
			if c.Name == "VEVENT" {
				result.Components[i] = join(c)
			}
		}
		return result
	}
	if i := overrideIndex(result, recurrenceID); i >= 0 {
		result.Components[i] = join(result.Components[i])
		return result
	}
	series, ok := seriesEvent(calendar)
	if !ok {
		return calendar
	}
	result.Components = append(result.Components, join(occurrence(series, *recurrenceID)))
	return result
}

// withOwnPartstat is event with the owner's ATTENDEE at partstat, through Replacing; unchanged
// without one. The PARTSTAT keeps its place among the parameters.
func withOwnPartstat(event Component, partstat string, own Own, dropRSVP bool) Component {
	attendees := event.All("ATTENDEE")
	if !slices.ContainsFunc(attendees, func(a Property) bool { return isOwn(a, own) }) {
		return event
	}
	for i, a := range attendees {
		if !isOwn(a, own) {
			continue
		}
		params := slices.DeleteFunc(slices.Clone(a.Params), func(q Parameter) bool {
			return q.Name == "PARTSTAT" || (dropRSVP && q.Name == "RSVP")
		})
		answer := Parameter{Name: "PARTSTAT", Values: []string{partstat}}
		if at := slices.IndexFunc(a.Params, func(q Parameter) bool { return q.Name == "PARTSTAT" }); at >= 0 && at <= len(params) {
			params = slices.Insert(params, at, answer)
		} else {
			params = append(params, answer)
		}
		attendees[i] = withParams(a, params)
	}
	return event.Replacing("ATTENDEE", attendees...)
}

// occurrence is one occurrence of the series as an override: the series' VEVENT without its
// recurrence, starting at recurrenceID and lasting as long.
func occurrence(series Component, recurrenceID Property) Component {
	params := slices.DeleteFunc(slices.Clone(recurrenceID.Params), func(q Parameter) bool { return q.Name == "RANGE" })
	start := NewProperty("DTSTART", recurrenceID.Value, params...)
	out := series.Replacing("RRULE").Replacing("RDATE").Replacing("EXDATE").Replacing("DTSTART", start).
		Replacing("RECURRENCE-ID", NewProperty("RECURRENCE-ID", recurrenceID.Value, params...))
	// A DURATION, or a DTEND that cannot be measured, stays as the series has it.
	fromP, ok1 := series.First("DTSTART")
	toP, ok2 := series.First("DTEND")
	if !ok1 || !ok2 {
		return out
	}
	from, fromForm, ok1 := parseICalTime(fromP.Value)
	to, toForm, ok2 := parseICalTime(toP.Value)
	first, form, ok3 := parseICalTime(recurrenceID.Value)
	if !ok1 || !ok2 || !ok3 {
		return out
	}
	// Two written alike (one zone, one form) are measured as their digits say, on the wall clock,
	// so an occurrence keeps its length across a change of daylight saving time. Start and end in
	// different zones or forms are measured as instants when both name one (RFC 5545 § 3.3.5).
	alike := fromForm == toForm && fromP.Param("TZID") == toP.Param("TZID")
	if fromAt, ok := instantOf(fromP); ok && !alike {
		if toAt, ok := instantOf(toP); ok {
			from, to = fromAt, toAt
		}
	}
	length := max(to.Sub(from), 0)
	endParams := params
	if form == formDate {
		endParams = slices.DeleteFunc(slices.Clone(params), func(q Parameter) bool { return q.Name == "TZID" })
	}
	return out.Replacing("DTEND", NewProperty("DTEND", formatICalTime(first.Add(length), form), endParams...))
}

// icalForm is how an iCalendar DATE or DATE-TIME value is written.
type icalForm int

const (
	formDate icalForm = iota
	formLocal
	formUTC
)

// parseICalTime reads a DATE or DATE-TIME value as its digits say (a local time as if it were
// UTC, which is enough to measure a length and to order stamps).
func parseICalTime(text string) (time.Time, icalForm, bool) {
	v := strings.ToUpper(trimBlanks(text))
	var form icalForm
	switch {
	case len(v) == 8:
		form = formDate
	case len(v) == 15:
		form = formLocal
	case len(v) == 16 && v[15] == 'Z':
		form = formUTC
	default:
		return time.Time{}, 0, false
	}
	year, ok1 := digits(v, 0, 4)
	month, ok2 := digits(v, 4, 2)
	day, ok3 := digits(v, 6, 2)
	if !ok1 || !ok2 || !ok3 || month < 1 || month > 12 || day < 1 || day > 31 {
		return time.Time{}, 0, false
	}
	hour, minute, second := 0, 0, 0
	if form != formDate {
		var ok4, ok5, ok6 bool
		hour, ok4 = digits(v, 9, 2)
		minute, ok5 = digits(v, 11, 2)
		second, ok6 = digits(v, 13, 2)
		if v[8] != 'T' || !ok4 || !ok5 || !ok6 || hour >= 24 || minute >= 60 || second > 60 {
			return time.Time{}, 0, false
		}
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC), form, true
}

func digits(text string, offset, length int) (int, bool) {
	if offset+length > len(text) {
		return 0, false
	}
	n := 0
	for i := offset; i < offset+length; i++ {
		c := text[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// formatICalTime writes an instant in a form, as UTC's wall time; the year is held to 0...9999.
func formatICalTime(at time.Time, form icalForm) string {
	at = at.UTC()
	day := fmt.Sprintf("%04d%02d%02d", min(max(at.Year(), 0), 9999), at.Month(), at.Day())
	if form == formDate {
		return day
	}
	text := fmt.Sprintf("%sT%02d%02d%02d", day, at.Hour(), at.Minute(), at.Second())
	if form == formUTC {
		text += "Z"
	}
	return text
}
