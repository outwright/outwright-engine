// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import "slices"

// The organiser's change written over the owner's copy on the server.

// KeepingOwn is calendar (the organiser's change) with what is the owner's in held (the copy it
// is written over) kept, as RFC 6638 › 3.2.2.1 leaves those to the attendee: the ORGANIZER's
// SCHEDULE-AGENT (it is the client's to set at the create, never to change), and on each VEVENT
// the held copy has too, the owner's VALARMs and, while its timing is unchanged, the owner's
// PARTSTAT.
func KeepingOwn(calendar, held Component, own Own) Component {
	agent := heldAgent(held)
	heldEvents := events(held)
	result := calendar
	result.Components = slices.Clone(calendar.Components)
	for i, c := range result.Components {
		if c.Name != "VEVENT" {
			continue
		}
		event := withAgent(c, agent)
		k, hasK := recurrenceKey(c)
		j := slices.IndexFunc(heldEvents, func(e Component) bool {
			ek, ok := recurrenceKey(e)
			return ok == hasK && ek == k
		})
		if j >= 0 {
			old := heldEvents[j]
			if answered := ownAnswer(old, own); sameTiming(c, old) && answered != "" {
				event = withOwnPartstat(event, answered, own, answered != "NEEDS-ACTION")
			}
			event.Components = withAlarmsOf(event.Components, old)
		}
		result.Components[i] = event
	}
	return result
}

// heldAgent is the SCHEDULE-AGENT of the held copy's ORGANIZER: the series', else the first
// event's; nil for none.
func heldAgent(held Component) *Parameter {
	agentOf := func(event Component) *Parameter {
		o, ok := event.First("ORGANIZER")
		if !ok {
			return nil
		}
		if i := slices.IndexFunc(o.Params, func(q Parameter) bool { return q.Name == "SCHEDULE-AGENT" }); i >= 0 {
			p := o.Params[i]
			return &Parameter{Name: p.Name, Values: slices.Clone(p.Values)}
		}
		return nil
	}
	if s, ok := seriesEvent(held); ok {
		if a := agentOf(s); a != nil {
			return a
		}
	}
	if all := events(held); len(all) > 0 {
		return agentOf(all[0])
	}
	return nil
}

// withAgent is the VEVENT's ORGANIZER with agent as its SCHEDULE-AGENT, or with none.
func withAgent(event Component, agent *Parameter) Component {
	organizers := event.All("ORGANIZER")
	if len(organizers) == 0 {
		return event
	}
	for i, o := range organizers {
		params := withoutParams(o.Params, "SCHEDULE-AGENT")
		if agent != nil {
			params = append(params, *agent)
		}
		organizers[i] = withParams(o, params)
	}
	return event.Replacing("ORGANIZER", organizers...)
}
