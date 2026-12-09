// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

func sameReminder(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// sameDetails is whether two events say the same.
func sameDetails(a, b model.EventDetails) bool {
	return a.Title == b.Title && a.Place == b.Place && a.Notes == b.Notes && a.Start == b.Start && a.End == b.End &&
		sameReminder(a.Reminder, b.Reminder) && slices.Equal(a.Attendees, b.Attendees) && a.Organizer == b.Organizer &&
		a.Status == b.Status && a.ShowAs == b.ShowAs && a.IsPrivate == b.IsPrivate && a.Sequence == b.Sequence
}

// revised is the VEVENT with what changed from old (nil for nothing) to next written into it,
// property by property; a property that did not change stays as it came, with its parameters.
func revised(event ical.Component, old *model.EventDetails, next model.EventDetails, organizer string) ical.Component {
	if old == nil || old.Title != next.Title {
		event = withText(event, "SUMMARY", next.Title)
	}
	if old == nil || old.Place != next.Place {
		event = withText(event, "LOCATION", next.Place)
	}
	if old == nil || old.Notes != next.Notes {
		event = withText(event, "DESCRIPTION", next.Notes)
	}
	if old == nil || old.Start != next.Start || old.End != next.End {
		event = event.Replacing("DTSTART", TimeProperty("DTSTART", next.Start)).
			Replacing("DTEND", TimeProperty("DTEND", next.End)).Replacing("DURATION")
	}
	if old == nil || !sameReminder(old.Reminder, next.Reminder) {
		event = alarmed(event, next.Reminder)
	}
	if old == nil || !slices.Equal(old.Attendees, next.Attendees) {
		event = people(event, next.Attendees, organizer)
	}
	return marked(event, old, next)
}

// marked is the VEVENT with STATUS, Show as (TRANSP, and X-MICROSOFT-CDO-BUSYSTATUS for what
// TRANSP can't say) and CLASS, where they changed.
func marked(event ical.Component, old *model.EventDetails, next model.EventDetails) ical.Component {
	if old == nil || old.Status != next.Status {
		status := map[model.EventStatus]string{model.StatusConfirmed: "CONFIRMED", model.StatusTentative: "TENTATIVE", model.StatusCancelled: "CANCELLED"}[next.Status]
		if status == "" {
			status = "CONFIRMED"
		}
		event = event.Replacing("STATUS", ical.NewProperty("STATUS", status))
	}
	if old == nil || old.ShowAs != next.ShowAs {
		transp := "OPAQUE"
		if next.ShowAs == model.ShowAsFree {
			transp = "TRANSPARENT"
		}
		busy := map[model.ShowAs]string{model.ShowAsBusy: "BUSY", model.ShowAsFree: "FREE", model.ShowAsTentative: "TENTATIVE", model.ShowAsAway: "OOF"}[next.ShowAs]
		if busy == "" {
			busy = "BUSY"
		}
		event = event.Replacing("TRANSP", ical.NewProperty("TRANSP", transp)).Replacing(busyStatus, ical.NewProperty(busyStatus, busy))
	}
	if (old != nil && old.IsPrivate) != next.IsPrivate {
		// Public is CLASS's default (RFC 5545 › 3.8.1.3): no line says it.
		if next.IsPrivate {
			event = event.Replacing("CLASS", ical.NewProperty("CLASS", "PRIVATE"))
		} else {
			event = event.Replacing("CLASS")
		}
	}
	return event
}

// sameText is whether two texts are the same but for the space around them: the editor trims what
// it saves, and a server's text often has line breaks around it, so neither is a change.
func sameText(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }

// Merged is three ways, as contacts are merged: the server's details (theirs), with every field
// the owner changed from base (what was first sent) taken from ours. A field both changed takes
// the owner's. Start and end go together; a text that differs from base only in the space around
// it is unchanged.
func Merged(base, ours, theirs model.EventDetails) model.EventDetails {
	result := theirs
	if !sameText(ours.Title, base.Title) {
		result.Title = ours.Title
	}
	if !sameText(ours.Place, base.Place) {
		result.Place = ours.Place
	}
	if !sameText(ours.Notes, base.Notes) {
		result.Notes = ours.Notes
	}
	if !sameReminder(ours.Reminder, base.Reminder) {
		result.Reminder = ours.Reminder
	}
	if !slices.Equal(ours.Attendees, base.Attendees) {
		result.Attendees = ours.Attendees
	}
	if ours.Status != base.Status {
		result.Status = ours.Status
	}
	if ours.ShowAs != base.ShowAs {
		result.ShowAs = ours.ShowAs
	}
	if ours.IsPrivate != base.IsPrivate {
		result.IsPrivate = ours.IsPrivate
	}
	if ours.Start != base.Start || ours.End != base.End {
		result.Start, result.End = ours.Start, ours.End
	}
	return result
}

// withText is a TEXT property set to value, its group and parameters kept (but an ALTREP, which
// named the old text); gone when the value is empty.
func withText(event ical.Component, name, value string) ical.Component {
	if value == "" {
		return event.Replacing(name)
	}
	held, _ := event.First(name)
	params := slices.DeleteFunc(slices.Clone(held.Params), func(p ical.Parameter) bool { return p.Name == "ALTREP" })
	line := ical.TextProperty(name, value, params...)
	line.Group = held.Group
	return event.Replacing(name, line)
}

// alarmed is the VEVENT with its first alarm shown (relative to the start, not after it) set to
// minutes before the start, or removed; one is added when there was none. Every other alarm
// stays.
func alarmed(event ical.Component, minutes *int) ical.Component {
	index := slices.IndexFunc(event.Components, func(c ical.Component) bool {
		_, ok := alarmMinutes(c)
		return ok
	})
	out := event
	switch {
	case index >= 0 && minutes != nil:
		out.Components = slices.Clone(event.Components)
		out.Components[index] = event.Components[index].Replacing("TRIGGER", ical.NewProperty("TRIGGER", triggerText(*minutes)))
	case index >= 0:
		out.Components = slices.Delete(slices.Clone(event.Components), index, index+1)
	case minutes != nil:
		out.Components = append(slices.Clone(event.Components), ical.Component{Name: "VALARM", Properties: []ical.Property{
			ical.NewProperty("ACTION", "DISPLAY"), ical.TextProperty("DESCRIPTION", "Reminder"),
			ical.NewProperty("TRIGGER", triggerText(*minutes)),
		}})
	}
	return out
}

// people is the VEVENT with ATTENDEE lines for attendees: a line already held for an address
// stays as it came (its PARTSTAT and SCHEDULE- parameters are the server's), a new one asks for
// an answer. ORGANIZER is there only with attendees: the one held, else the account.
func people(event ical.Component, attendees []model.Attendee, organizer string) ical.Component {
	held := map[string]ical.Property{}
	for _, line := range event.All("ATTENDEE") {
		key := strings.ToLower(address(line.Value))
		if _, seen := held[key]; !seen {
			held[key] = line
		}
	}
	lines := make([]ical.Property, 0, len(attendees))
	for _, a := range attendees {
		if line, ok := held[strings.ToLower(a.Email)]; ok {
			lines = append(lines, line)
		} else {
			lines = append(lines, attendeeLine(a))
		}
	}
	result := event.Replacing("ATTENDEE", lines...)
	if len(attendees) == 0 {
		return result.Replacing("ORGANIZER")
	}
	if _, ok := result.First("ORGANIZER"); !ok {
		result = result.Replacing("ATTENDEE", append([]ical.Property{ical.NewProperty("ORGANIZER", "mailto:"+organizer)}, lines...)...)
	}
	return result
}

func attendeeLine(person model.Attendee) ical.Property {
	var params []ical.Parameter
	if person.Name != "" {
		params = append(params, ical.Parameter{Name: "CN", Values: []string{person.Name}})
	}
	role := person.Role
	if role == "" {
		role = "REQ-PARTICIPANT"
	}
	partstat, ok := partstat(person.Response)
	if !ok {
		partstat = "DELEGATED"
	}
	params = append(params,
		ical.Parameter{Name: "ROLE", Values: []string{role}},
		ical.Parameter{Name: "PARTSTAT", Values: []string{partstat}},
		ical.Parameter{Name: "RSVP", Values: []string{"TRUE"}})
	return ical.NewProperty("ATTENDEE", "mailto:"+person.Email, params...)
}

// withZones is the calendar with a VTIMEZONE for every zone its events name that the system
// knows and the object does not define yet, placed before the first event.
func withZones(c ical.Component) ical.Component {
	defined := map[string]bool{}
	for _, z := range c.Components {
		if z.Name == "VTIMEZONE" {
			if tzid, ok := z.First("TZID"); ok {
				defined[tzid.Value] = true
			}
		}
	}
	type need struct {
		tzid string
		year int
	}
	var needed []need
	for _, event := range c.Components {
		if event.Name != "VEVENT" {
			continue
		}
		for _, line := range event.Properties {
			switch line.Name {
			case "DTSTART", "DTEND", "RECURRENCE-ID", "EXDATE", "RDATE":
			default:
				continue
			}
			tzid, ok := line.LookupParam("TZID")
			if !ok || defined[tzid] || slices.ContainsFunc(needed, func(n need) bool { return n.tzid == tzid }) {
				continue
			}
			year := 2026
			if w, _, ok := dateTime(line.Value[:min(len(line.Value), 15)]); ok {
				year = w.Year
			}
			needed = append(needed, need{tzid, year})
		}
	}
	var zones []ical.Component
	for _, n := range needed[:min(len(needed), zoneCap)] {
		if z, ok := VTimezone(n.tzid, n.year); ok {
			zones = append(zones, z)
		}
	}
	if len(zones) == 0 {
		return c
	}
	place := slices.IndexFunc(c.Components, func(e ical.Component) bool { return e.Name == "VEVENT" })
	if place < 0 {
		place = len(c.Components)
	}
	result := c
	result.Components = slices.Insert(slices.Clone(c.Components), place, zones...)
	return result
}
