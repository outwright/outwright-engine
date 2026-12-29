// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Counter is the guest's proposal of a new time (RFC 5546 › 3.2.7), built from the stored copy as
// Reply is: the occurrence for recurrenceID (or the series), the owner as its one ATTENDEE at
// partstat (the answer that goes with it), DTSTART and DTEND the proposed ones (a DURATION
// dropped), the comment on one line. False as Reply is, and for an empty start or end.
func Counter(calendar Component, ownEmail, partstat string, recurrenceID *Property, start, end Property, comment string, now time.Time) (Component, bool) {
	answer := token(partstat)
	if answer == "" || trimBlanks(start.Value) == "" || trimBlanks(end.Value) == "" {
		return Component{}, false
	}
	source, ok := replySource(calendar, recurrenceID)
	if !ok {
		return Component{}, false
	}
	organizer, ok := source.First("ORGANIZER")
	if !ok {
		return Component{}, false
	}
	event, ok := replyEvent(source, organizer, ownEmail, answer, oneLine(comment), now)
	if !ok {
		return Component{}, false
	}
	start.Name, end.Name = "DTSTART", "DTEND"
	event = event.Replacing("DURATION").Replacing("DTSTART", start).Replacing("DTEND", end)
	return newMessage(MethodCounter, []Component{event}, calendar), true
}

// DeclineCounter is the organiser's refusal of a guest's proposal (RFC 5546 › 3.2.8), built from
// the organiser's copy: the occurrence for recurrenceID (or the series), its UID, SEQUENCE and
// ORGANIZER, the guest as the one ATTENDEE. False without an ORGANIZER or a guest address.
func DeclineCounter(calendar Component, guest string, recurrenceID *Property, now time.Time) (Component, bool) {
	to := address(oneLine(guest))
	if to == "" {
		return Component{}, false
	}
	source, ok := replySource(calendar, recurrenceID)
	if !ok {
		return Component{}, false
	}
	organizer, ok := source.First("ORGANIZER")
	if !ok {
		return Component{}, false
	}
	attendee := NewProperty("ATTENDEE", "mailto:"+to)
	if i := slices.IndexFunc(source.All("ATTENDEE"), func(a Property) bool { return address(a.Value) == to }); i >= 0 {
		attendee = withoutScheduling(source.All("ATTENDEE")[i])
	}
	var props []Property
	props = append(props, firstOf(source, "UID")...)
	props = append(props, firstOf(source, "RECURRENCE-ID")...)
	props = append(props, NewProperty("SEQUENCE", strconv.Itoa(sequence(source))), NewProperty("DTSTAMP", formatICalTime(now, formUTC)))
	props = append(props, withoutScheduling(organizer), attendee)
	return newMessage(MethodDeclineCounter, []Component{{Name: "VEVENT", Properties: props}}, calendar), true
}

// Forwarded is the held invitation as a REQUEST to pass on to someone not invited (RFC 5546 ›
// 3.2.2.6): every VEVENT as held, ORGANIZER and ATTENDEEs unchanged but for the CalDAV server's
// SCHEDULE- parameters, without the owner's alarms. False without a VEVENT or an ORGANIZER.
func Forwarded(calendar Component) (Component, bool) {
	all := events(calendar)
	if len(all) == 0 || len(all) > MaxComponents {
		return Component{}, false
	}
	sent := make([]Component, 0, len(all))
	for _, e := range all {
		if !hasProp(e, "ORGANIZER") {
			return Component{}, false
		}
		out := e
		out.Components = nil
		out.Properties = make([]Property, len(e.Properties))
		for i, p := range e.Properties {
			if p.Name == "ORGANIZER" || p.Name == "ATTENDEE" {
				p = withoutScheduling(p)
			}
			out.Properties[i] = p
		}
		sent = append(sent, out)
	}
	return newMessage(MethodRequest, sent, calendar), true
}

// ProposalOf is a COUNTER's proposed DTSTART and DTEND and its COMMENT, from its series event
// (else its first); false when either time is missing.
func ProposalOf(m ITIPMessage) (start, end Property, comment string, ok bool) {
	event, found := seriesEvent(m.Calendar)
	if !found {
		all := events(m.Calendar)
		if len(all) == 0 {
			return Property{}, Property{}, "", false
		}
		event = all[0]
	}
	start, hasStart := event.First("DTSTART")
	end, hasEnd := event.First("DTEND")
	if !hasStart || !hasEnd {
		return Property{}, Property{}, "", false
	}
	if c, found := event.First("COMMENT"); found {
		comment = oneLine(c.Text())
	}
	return start, end, comment, true
}

// DisallowsCounter is whether the organiser forbids proposals of a new time: Outlook's
// X-MICROSOFT-DISALLOW-COUNTER:TRUE on the event.
func DisallowsCounter(event Component) bool {
	p, ok := event.First("X-MICROSOFT-DISALLOW-COUNTER")
	return ok && strings.EqualFold(trimBlanks(p.Value), "TRUE")
}

// IsForward reports whether a REQUEST came from one of its guests, not its organiser: an
// invitation passed on (RFC 5546 › 3.2.2.6). The sender is an ATTENDEE of every VEVENT.
func IsForward(m ITIPMessage, sender string) bool {
	from := address(sender)
	all := events(m.Calendar)
	if m.Method != MethodRequest || from == "" || from == m.Organizer || len(all) == 0 {
		return false
	}
	for _, e := range all {
		if !slices.ContainsFunc(e.All("ATTENDEE"), func(a Property) bool { return address(a.Value) == from }) {
			return false
		}
	}
	return true
}

// Inviting is the REQUEST with email added as a guest (NEEDS-ACTION, RSVP) to every VEVENT that
// does not list it: the recipient of a forward, who answers its organiser.
func Inviting(m ITIPMessage, email string) ITIPMessage {
	to := address(email)
	if to == "" {
		return m
	}
	out := m
	out.Calendar.Components = slices.Clone(m.Calendar.Components)
	for i, c := range out.Calendar.Components {
		if c.Name != "VEVENT" || slices.ContainsFunc(c.All("ATTENDEE"), func(a Property) bool { return address(a.Value) == to }) {
			continue
		}
		c.Properties = append(slices.Clone(c.Properties), NewProperty("ATTENDEE", "mailto:"+to,
			Parameter{Name: "PARTSTAT", Values: []string{"NEEDS-ACTION"}}, Parameter{Name: "RSVP", Values: []string{"TRUE"}}))
		out.Calendar.Components[i] = c
	}
	if !slices.ContainsFunc(m.Attendees, func(a ITIPAttendee) bool { return a.Email == to }) {
		out.Attendees = append(slices.Clone(m.Attendees), ITIPAttendee{Email: to, Partstat: "NEEDS-ACTION"})
	}
	return out
}
