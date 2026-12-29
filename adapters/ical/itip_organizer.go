// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// The organiser's side of iTIP (RFC 5546): who the app mails when the owner's own meeting
// changes, and the REQUEST and CANCEL it mails them (iMIP, RFC 6047).

// maxMailed is the most guests one meeting's mail goes to.
const maxMailed = 500

// ITIPMail is one message to mail: the guests (addresses) it goes to, and its VCALENDAR.
type ITIPMail struct {
	Guests   []string
	Calendar Component
}

// lead is the series VEVENT, else the first.
func lead(calendar Component) (Component, bool) {
	if s, ok := seriesEvent(calendar); ok {
		return s, true
	}
	all := events(calendar)
	if len(all) == 0 {
		return Component{}, false
	}
	return all[0], true
}

// MailedAttendees is the guests the app mails for the owner's meeting: every ATTENDEE but the
// owner, once, across the meeting's VEVENTs, when the ORGANIZER is own. A server that
// schedules (RFC 6638 › 2) mails those it handles itself, so then only the ones whose
// SCHEDULE-AGENT is CLIENT (› 7.1); one whose SCHEDULE-AGENT is NONE is mailed by nobody.
// Addresses lower-cased, without mailto:; none for a meeting someone else organises.
func MailedAttendees(calendar Component, own Own, serverSchedules bool) []string {
	l, ok := lead(calendar)
	if !ok {
		return nil
	}
	organizer, ok := l.First("ORGANIZER")
	if !ok || !own.has(address(organizer.Value)) {
		return nil
	}
	seen := map[string]bool{}
	var mailed []string
	for _, e := range events(calendar) {
		for _, a := range e.All("ATTENDEE") {
			if len(mailed) >= maxMailed {
				return mailed
			}
			email := address(a.Value)
			if email == "" || isOwn(a, own) || seen[email] {
				continue
			}
			seen[email] = true
			switch strings.ToUpper(a.Param("SCHEDULE-AGENT")) {
			case "NONE":
			case "CLIENT":
				mailed = append(mailed, email)
			default:
				if !serverSchedules {
					mailed = append(mailed, email)
				}
			}
		}
	}
	return mailed
}

// Requests is the REQUESTs for the owner's meeting as it now is, to guests (addresses): each
// guest is sent the VEVENTs that list them (the series, its overrides, or one occurrence alone,
// RFC 5546 › 3.2.2), so guests listed on the same ones share one REQUEST. Stamped now, with the
// zones the VEVENTs use; nothing of the owner's own goes: no alarms, no X- properties or
// parameters, no CalDAV server's SCHEDULE- parameters. None for a meeting without ORGANIZER.
func Requests(calendar Component, guests []string, now time.Time) []ITIPMail {
	l, ok := lead(calendar)
	if !ok || !hasProp(l, "ORGANIZER") {
		return nil
	}
	uid, ok := l.First("UID")
	if !ok {
		return nil
	}
	stamp := NewProperty("DTSTAMP", formatICalTime(now, formUTC))
	meeting := sameUID(calendar, uid.Value)
	type group struct {
		indices []int
		guests  []string
	}
	var groups []group
	for _, g := range guests {
		guest := address(g)
		if guest == "" {
			continue
		}
		var indices []int
		for i, e := range meeting {
			if lists(e, guest) {
				indices = append(indices, i)
			}
		}
		if len(indices) == 0 {
			continue
		}
		if at := slices.IndexFunc(groups, func(gr group) bool { return slices.Equal(gr.indices, indices) }); at >= 0 {
			groups[at].guests = append(groups[at].guests, guest)
		} else {
			groups = append(groups, group{indices: indices, guests: []string{guest}})
		}
	}
	var out []ITIPMail
	for _, gr := range groups {
		var sent []Component
		for _, i := range gr.indices {
			event := sharedEvent(meeting[i]).Replacing("DTSTAMP", stamp)
			event.Components = nil
			if !hasProp(event, "RECURRENCE-ID") {
				event.Properties = append(event.Properties, leftOut(meeting, gr.indices)...)
			}
			sent = append(sent, event)
		}
		out = append(out, ITIPMail{Guests: gr.guests, Calendar: newMessage(MethodRequest, sent, calendar)})
	}
	return out
}

// leftOut is an EXDATE (RFC 5545 › 3.8.5.1) for each override of meeting that is not among
// sent: an occurrence the guests were taken off stays off for them when a client reads the
// series REQUEST as the whole meeting (RFC 5546 › 3.2.2), with no CANCEL each time. The
// RECURRENCE-ID's value and form; a RANGE is the override's own and not carried.
func leftOut(meeting []Component, sent []int) []Property {
	var out []Property
	for i, e := range meeting {
		id, ok := e.First("RECURRENCE-ID")
		if !ok || slices.Contains(sent, i) {
			continue
		}
		id = sharedProperty(id)
		out = append(out, Property{Name: "EXDATE", Params: withoutParams(id.Params, "RANGE"), Value: id.Value})
	}
	return out
}

// sameUID is the VEVENTs of one UID, at most a resource's worth.
func sameUID(calendar Component, uid string) []Component {
	var out []Component
	for _, e := range events(calendar) {
		if len(out) == MaxComponents {
			break
		}
		if u, ok := e.First("UID"); ok && u.Value == uid {
			out = append(out, e)
		}
	}
	return out
}

// OccurrenceCancels is the CANCELs of single occurrences (RFC 5546 › 3.2.5): a guest of the
// series that an override no longer lists is told that occurrence is off for them, with its
// RECURRENCE-ID and SEQUENCE. One per override, to every such guest among guests. before is the
// meeting as the guests were last told it (nil for a new one): a guest already left out of that
// occurrence there, while on its series, has had the CANCEL and is not sent it again.
func OccurrenceCancels(calendar Component, before *Component, guests []string, now time.Time) []ITIPMail {
	series, ok := seriesEvent(calendar)
	if !ok {
		return nil
	}
	organizer, ok1 := series.First("ORGANIZER")
	uid, ok2 := series.First("UID")
	if !ok1 || !ok2 {
		return nil
	}
	var invited []string
	for _, g := range guests {
		if a := address(g); lists(series, a) {
			invited = append(invited, a)
		}
	}
	// The overrides the guests were told, by their RECURRENCE-ID's key.
	told := map[string]Component{}
	var toldSeries Component
	if before != nil {
		if s, ok := seriesEvent(*before); ok {
			if u, ok := s.First("UID"); ok && u.Value == uid.Value {
				toldSeries = s
				for _, e := range sameUID(*before, uid.Value) {
					if k, ok := recurrenceKey(e); ok {
						told[k] = e
					}
				}
			}
		}
	}
	var out []ITIPMail
	for _, o := range sameUID(calendar, uid.Value) {
		k, ok := recurrenceKey(o)
		if !ok {
			continue
		}
		was, wasTold := told[k]
		var off []string
		for _, g := range invited {
			if lists(o, g) || wasTold && lists(toldSeries, g) && !lists(was, g) {
				continue
			}
			off = append(off, g)
		}
		if len(off) == 0 {
			continue
		}
		event := cancelledFor(o, organizer, off, sequence(o), now)
		out = append(out, ITIPMail{Guests: off, Calendar: newMessage(MethodCancel, []Component{event}, calendar)})
	}
	return out
}

// Cancel is the CANCEL of the owner's whole meeting for attendees (addresses): the series'
// identity and time, STATUS:CANCELLED, only those ATTENDEEs. raisingSequence: SEQUENCE one past
// the one calendar holds, as a cancellation is a revision of its own (the sync builds it from
// the meeting as it was before the change that cancels). False for no one, or a meeting without
// ORGANIZER.
func Cancel(calendar Component, attendees []string, raisingSequence bool, now time.Time) (Component, bool) {
	var named []string
	for _, a := range attendees {
		if len(named) == maxMailed {
			break
		}
		if a = address(a); a != "" {
			named = append(named, a)
		}
	}
	l, ok := lead(calendar)
	if len(named) == 0 || !ok {
		return Component{}, false
	}
	organizer, ok := l.First("ORGANIZER")
	if !ok {
		return Component{}, false
	}
	seq := sequence(l)
	if raisingSequence {
		seq = min(seq+1, 1<<31-1)
	}
	return newMessage(MethodCancel, []Component{cancelledFor(l, organizer, named, seq, now)}, calendar), true
}

// cancelledFor is a cancelled VEVENT for source: its identity and time, STATUS:CANCELLED, the
// ORGANIZER and only the ATTENDEEs named (as source lists them, else made from the address).
func cancelledFor(source Component, organizer Property, attendees []string, seq int, now time.Time) Component {
	held := source.All("ATTENDEE")
	var props []Property
	props = append(props, firstOf(source, "UID")...)
	props = append(props, sharedAll(firstOf(source, "RECURRENCE-ID"))...)
	props = append(props, NewProperty("SEQUENCE", strconv.Itoa(seq)), NewProperty("DTSTAMP", formatICalTime(now, formUTC)))
	props = append(props, sharedAll(firstOf(source, "DTSTART"))...)
	props = append(props, sharedAll(endOf(source))...)
	props = append(props, firstOf(source, "RRULE")...)
	props = append(props, sharedAll(firstOf(source, "SUMMARY"))...)
	props = append(props, NewProperty("STATUS", "CANCELLED"))
	if o, ok := source.First("ORGANIZER"); ok {
		organizer = o
	}
	props = append(props, sharedProperty(organizer))
	for _, email := range attendees {
		if i := slices.IndexFunc(held, func(a Property) bool { return address(a.Value) == email }); i >= 0 {
			props = append(props, sharedProperty(held[i]))
		} else {
			props = append(props, NewProperty("ATTENDEE", "mailto:"+email))
		}
	}
	return Component{Name: "VEVENT", Properties: props}
}

// lists reports whether event lists guest (an address) as an ATTENDEE.
func lists(event Component, guest string) bool {
	return slices.ContainsFunc(event.All("ATTENDEE"), func(a Property) bool { return address(a.Value) == guest })
}

// sharedEvent is what of the owner's meeting a guest is sent: no X- properties, and no X- or
// SCHEDULE- parameters (a CalDAV server's, RFC 6638), on a VEVENT or one property.
func sharedEvent(event Component) Component {
	out := event
	out.Properties = nil
	for _, p := range event.Properties {
		if !strings.HasPrefix(strings.ToUpper(p.Name), "X-") {
			out.Properties = append(out.Properties, sharedProperty(p))
		}
	}
	return out
}

func sharedProperty(p Property) Property {
	line := withoutScheduling(p)
	return withParams(line, slices.DeleteFunc(line.Params, func(q Parameter) bool { return strings.HasPrefix(strings.ToUpper(q.Name), "X-") }))
}

func sharedAll(props []Property) []Property {
	for i, p := range props {
		props[i] = sharedProperty(p)
	}
	return props
}

// Stamp is when the message was made: the DTSTAMP of its series VEVENT (or its first); false
// when unreadable. Of two messages of one SEQUENCE the later stamp is the newer (RFC 5546 ›
// 2.1.5).
func Stamp(m ITIPMessage) (time.Time, bool) {
	l, ok := lead(m.Calendar)
	if !ok {
		return time.Time{}, false
	}
	return stampOf(l)
}
