// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// iTIP (RFC 5546) on the iCalendar tree: reading a message, who may apply it, applying it to the
// stored copy, the owner's answer and the REPLY, and the organiser's REQUESTs and CANCELs. Pure:
// no I/O, and no model type in its API (the model only resolves a TZID to its zone).

// ITIPMethod is an iTIP method the engine acts on; any other is an ordinary attachment.
type ITIPMethod string

// The methods.
const (
	MethodRequest ITIPMethod = "REQUEST"
	MethodAdd     ITIPMethod = "ADD"
	MethodCancel  ITIPMethod = "CANCEL"
	MethodReply   ITIPMethod = "REPLY"
	// MethodCounter is a guest's proposal of a new time (RFC 5546 › 3.2.7).
	MethodCounter ITIPMethod = "COUNTER"
	// MethodDeclineCounter is the organiser's refusal of one (RFC 5546 › 3.2.8).
	MethodDeclineCounter ITIPMethod = "DECLINECOUNTER"
)

// ITIPAttendee is an ATTENDEE of a message: the address lower-cased without mailto:, and its
// PARTSTAT upper-cased (NEEDS-ACTION when absent).
type ITIPAttendee struct {
	Email, Partstat string
}

// ITIPMessage is an iTIP message as read from the calendar part of a mail. Everything in it came
// from the sender.
type ITIPMessage struct {
	Method ITIPMethod
	UID    string
	// RecurrenceID is the RECURRENCE-ID as given: the message is about one occurrence. Nil when
	// it holds the series.
	RecurrenceID *Property
	Sequence     int
	// Organizer is the ORGANIZER's address, lower-cased, without mailto:; empty for none.
	Organizer string
	Attendees []ITIPAttendee
	// Calendar is the whole VCALENDAR.
	Calendar Component
}

// prodID is the PRODID of what the engine writes.
const prodID = "-//Outwright//Outwright//EN"

// ReadITIP reads the iTIP message in data; false when it is unreadable, has no VEVENT, a VEVENT
// without a UID or VEVENTs of more than one UID, or a METHOD other than the six. The
// VCALENDAR's METHOD wins over method (the Content-Type's).
func ReadITIP(data []byte, method string) (ITIPMessage, bool) {
	calendar, err := Read(data)
	if err != nil {
		return ITIPMessage{}, false
	}
	named := ""
	if p, ok := calendar.First("METHOD"); ok {
		named = token(p.Value)
	}
	if named == "" {
		named = token(method)
	}
	kind := ITIPMethod(named)
	switch kind {
	case MethodRequest, MethodAdd, MethodCancel, MethodReply, MethodCounter, MethodDeclineCounter:
	default:
		return ITIPMessage{}, false
	}
	all := events(calendar)
	if len(all) == 0 {
		return ITIPMessage{}, false
	}
	uid := ""
	for i, e := range all {
		p, _ := e.First("UID")
		this := trimBlanks(p.Value)
		if i == 0 {
			uid = this
		}
		if this == "" || this != uid {
			return ITIPMessage{}, false
		}
	}
	primary, ok := seriesEvent(calendar)
	if !ok {
		primary = all[0]
	}
	m := ITIPMessage{Method: kind, UID: uid, Sequence: sequence(primary), Calendar: calendar}
	if p, ok := primary.First("ORGANIZER"); ok {
		m.Organizer = address(p.Value)
	}
	for _, a := range primary.All("ATTENDEE") {
		partstat, ok := a.LookupParam("PARTSTAT")
		if !ok {
			partstat = "NEEDS-ACTION"
		}
		m.Attendees = append(m.Attendees, ITIPAttendee{Email: address(a.Value), Partstat: token(partstat)})
	}
	if p, ok := primary.First("RECURRENCE-ID"); ok {
		m.RecurrenceID = &p
	}
	return m, true
}

// SenderMayApply reports whether sender may send this message: a REQUEST, ADD, CANCEL or
// DECLINECOUNTER only its ORGANIZER; a REPLY or COUNTER only its one ATTENDEE.
func SenderMayApply(m ITIPMessage, sender string) bool {
	from := address(sender)
	if from == "" {
		return false
	}
	switch m.Method {
	case MethodRequest, MethodAdd, MethodCancel, MethodDeclineCounter:
		return m.Organizer == from
	case MethodReply, MethodCounter:
		if len(m.Attendees) != 1 {
			return false
		}
		everyone := map[string]bool{}
		for _, e := range events(m.Calendar) {
			for _, a := range e.All("ATTENDEE") {
				everyone[address(a.Value)] = true
			}
		}
		return len(everyone) == 1 && everyone[from]
	}
	return false
}

// IsNewer reports whether the message is newer than the stored copy of the same occurrence (or
// of the series): a greater SEQUENCE, or the same one with a later DTSTAMP.
func IsNewer(m ITIPMessage, stored Component) bool {
	wanted, hasWanted := key(m.RecurrenceID)
	old, found := Component{}, false
	for _, e := range events(stored) {
		if k, ok := recurrenceKey(e); ok == hasWanted && k == wanted {
			old, found = e, true
			break
		}
	}
	if !found {
		old, found = seriesEvent(stored)
	}
	if !found {
		return true
	}
	current := sequence(old)
	if m.Sequence != current {
		return m.Sequence > current
	}
	incoming, ok := seriesEvent(m.Calendar)
	if !ok {
		all := events(m.Calendar)
		if len(all) == 0 {
			return false
		}
		incoming = all[0]
	}
	newStamp, ok1 := stampOf(incoming)
	oldStamp, ok2 := stampOf(old)
	return ok1 && ok2 && newStamp.After(oldStamp)
}

func stampOf(event Component) (time.Time, bool) {
	p, ok := event.First("DTSTAMP")
	if !ok {
		return time.Time{}, false
	}
	at, _, ok := parseICalTime(p.Value)
	return at, ok
}

// RepliesByClient reports whether the copy says the client handles its scheduling messages:
// SCHEDULE-AGENT=CLIENT on an ORGANIZER (RFC 6638 › 7.1). Otherwise a server that schedules
// sends the owner's replies.
func RepliesByClient(calendar Component) bool {
	for _, e := range events(calendar) {
		for _, o := range e.All("ORGANIZER") {
			if strings.ToUpper(o.Param("SCHEDULE-AGENT")) == "CLIENT" {
				return true
			}
		}
	}
	return false
}

// SettingScheduleAgentClient puts SCHEDULE-AGENT=CLIENT on every ORGANIZER (RFC 6638 › 7.1): the
// server sends nothing for it.
func SettingScheduleAgentClient(calendar Component) Component {
	return scheduleAgentClient(calendar, 0)
}

func scheduleAgentClient(c Component, depth int) Component {
	if depth >= MaxDepth*2 {
		return c
	}
	result := c
	if organizers := c.All("ORGANIZER"); len(organizers) > 0 {
		for i, o := range organizers {
			organizers[i] = withParams(o, append(withoutParams(o.Params, "SCHEDULE-AGENT"), Parameter{Name: "SCHEDULE-AGENT", Values: []string{"CLIENT"}}))
		}
		result = result.Replacing("ORGANIZER", organizers...)
	}
	result.Components = make([]Component, len(c.Components))
	for i, child := range c.Components {
		result.Components[i] = scheduleAgentClient(child, depth+1)
	}
	return result
}

// Reply is the iMIP REPLY (RFC 6047) for the owner's answer, built from the stored copy: the
// occurrence for recurrenceID (or the series), with only the owner's ATTENDEE. An answer for the
// whole series also carries one VEVENT per override the copy holds (RFC 5546 › 3.2.3), the
// owner's answer on each, so the organiser's per-occurrence answers follow it. False when that
// VEVENT has no ORGANIZER or no ATTENDEE for ownEmail. A comment is each VEVENT's COMMENT (RFC
// 5546 › 3.2.3 allows one in a REPLY), on one line: CR, LF and NUL never reach the property.
func Reply(calendar Component, ownEmail, partstat string, recurrenceID *Property, now time.Time, comment string) (Component, bool) {
	answer := token(partstat)
	note := oneLine(comment)
	if answer == "" {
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
	main, ok := replyEvent(source, organizer, ownEmail, answer, note, now)
	if !ok {
		return Component{}, false
	}
	replied := []Component{main}
	if recurrenceID == nil && !hasProp(source, "RECURRENCE-ID") {
		uid, _ := source.First("UID")
		count := 0
		for _, e := range events(calendar) {
			if u, ok := e.First("UID"); !hasProp(e, "RECURRENCE-ID") || !ok || u.Value != uid.Value {
				continue
			}
			if count++; count > MaxComponents {
				break
			}
			if r, ok := replyEvent(e, organizer, ownEmail, answer, note, now); ok {
				replied = append(replied, r)
			}
		}
	}
	return newMessage(MethodReply, replied, calendar), true
}

// replyEvent is one VEVENT of a REPLY: source's identity and time, its ORGANIZER (else
// organizer), the owner's ATTENDEE at the answer's PARTSTAT and its comment. False when source
// has no ATTENDEE for ownEmail.
func replyEvent(source Component, organizer Property, ownEmail, partstat, comment string, now time.Time) (Component, bool) {
	i := slices.IndexFunc(source.All("ATTENDEE"), func(a Property) bool { return isOwn(a, Own{ownEmail}) })
	if i < 0 {
		return Component{}, false
	}
	own := source.All("ATTENDEE")[i]
	var props []Property
	props = append(props, firstOf(source, "UID")...)
	props = append(props, firstOf(source, "RECURRENCE-ID")...)
	props = append(props, NewProperty("SEQUENCE", strconv.Itoa(sequence(source))), NewProperty("DTSTAMP", formatICalTime(now, formUTC)))
	props = append(props, firstOf(source, "DTSTART")...)
	props = append(props, endOf(source)...)
	props = append(props, firstOf(source, "SUMMARY")...)
	if o, ok := source.First("ORGANIZER"); ok {
		organizer = o
	}
	props = append(props, withoutScheduling(organizer))
	attendee := withoutScheduling(own)
	attendee = withParams(attendee, append(withoutParams(attendee.Params, "PARTSTAT", "RSVP"), Parameter{Name: "PARTSTAT", Values: []string{partstat}}))
	props = append(props, attendee)
	if comment != "" {
		props = append(props, TextProperty("COMMENT", comment))
	}
	return Component{Name: "VEVENT", Properties: props}, true
}

// replySource is the VEVENT a REPLY answers for: the override, or the occurrence made from the
// series.
func replySource(calendar Component, recurrenceID *Property) (Component, bool) {
	if recurrenceID == nil {
		if s, ok := seriesEvent(calendar); ok {
			return s, true
		}
		all := events(calendar)
		if len(all) == 0 {
			return Component{}, false
		}
		return all[0], true
	}
	if o, ok := override(calendar, *recurrenceID); ok {
		return o, true
	}
	s, ok := seriesEvent(calendar)
	if !ok {
		return Component{}, false
	}
	return occurrence(s, *recurrenceID), true
}

// newMessage is a VCALENDAR of method holding events and the zones of calendar they use.
func newMessage(method ITIPMethod, sent []Component, calendar Component) Component {
	used := map[string]bool{}
	for _, e := range sent {
		for _, p := range e.Properties {
			if id, ok := p.LookupParam("TZID"); ok {
				used[id] = true
			}
		}
	}
	var components []Component
	for _, z := range calendar.Components {
		if id, ok := z.First("TZID"); z.Name == "VTIMEZONE" && ok && used[id.Value] {
			components = append(components, z)
		}
	}
	header := []Property{NewProperty("VERSION", "2.0"), NewProperty("PRODID", prodID), NewProperty("METHOD", string(method))}
	return Component{Name: "VCALENDAR", Properties: header, Components: append(components, sent...)}
}

// Pieces.

// withoutScheduling drops the SCHEDULE- parameters: they are a CalDAV server's (RFC 6638), and
// iMIP carries none.
func withoutScheduling(p Property) Property {
	return withParams(p, slices.DeleteFunc(slices.Clone(p.Params), func(q Parameter) bool { return strings.HasPrefix(q.Name, "SCHEDULE-") }))
}

// withParams is p with other parameters; the slice is p's own from then on.
func withParams(p Property, params []Parameter) Property {
	p.Params = params
	return p
}

// withoutParams is a copy of params without those called any of names.
func withoutParams(params []Parameter, names ...string) []Parameter {
	return slices.DeleteFunc(slices.Clone(params), func(q Parameter) bool { return slices.Contains(names, q.Name) })
}

// firstOf is the first property called name, as a list of none or one.
func firstOf(c Component, name string) []Property {
	if p, ok := c.First(name); ok {
		return []Property{p}
	}
	return nil
}

// endOf is the DTEND, else the DURATION, as a list of none or one.
func endOf(c Component) []Property {
	if end := firstOf(c, "DTEND"); end != nil {
		return end
	}
	return firstOf(c, "DURATION")
}

func hasProp(c Component, name string) bool {
	_, ok := c.First(name)
	return ok
}

// maxToken is the longest token kept: a METHOD or a PARTSTAT is a word.
const maxToken = 64

// token is a value upper-cased, letters, digits and "-" only, at most maxToken.
func token(value string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(value) {
		if b.Len() == maxToken {
			break
		}
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// oneLine is text on one line: CR and LF become spaces, NUL goes; trimmed.
func oneLine(text string) string {
	return trimBlanks(lineJoiner.Replace(text))
}

var lineJoiner = strings.NewReplacer("\x00", "", "\r", " ", "\n", " ")

// address is a CAL-ADDRESS as an address: without mailto:, lower-cased.
func address(value string) string {
	text := trimBlanks(value)
	if len(text) >= 7 && strings.EqualFold(text[:7], "mailto:") {
		text = text[7:]
	}
	return strings.ToLower(trimBlanks(text))
}

// Own is every address of the owner's account, the one to answer as first; matched without
// mailto: and case.
type Own []string

// has is whether the address (as address gives it) is one of the owner's.
func (o Own) has(addr string) bool {
	if addr == "" {
		return false
	}
	for _, e := range o {
		if address(e) == addr {
			return true
		}
	}
	return false
}

func isOwn(attendee Property, own Own) bool { return own.has(address(attendee.Value)) }

func events(calendar Component) []Component {
	var out []Component
	for _, c := range calendar.Components {
		if c.Name == "VEVENT" {
			out = append(out, c)
		}
	}
	return out
}

// seriesEvent is the VEVENT without RECURRENCE-ID: the series, or the single event.
func seriesEvent(calendar Component) (Component, bool) {
	for _, e := range events(calendar) {
		if !hasProp(e, "RECURRENCE-ID") {
			return e, true
		}
	}
	return Component{}, false
}

// key is what RECURRENCE-IDs are matched on: the instant it names, so that one written in UTC and
// one in its zone are the same occurrence (RFC 5545 § 3.8.4.4); else (a date, a floating time, a
// zone only a VTIMEZONE defines) the value, trimmed and upper-cased. False for none.
func key(recurrenceID *Property) (string, bool) {
	if recurrenceID == nil {
		return "", false
	}
	if at, ok := instantOf(*recurrenceID); ok {
		return "@" + strconv.FormatInt(at.Unix(), 10), true
	}
	return strings.ToUpper(trimBlanks(recurrenceID.Value)), true
}

// instantOf is the instant a DATE-TIME property names: a UTC time, or a local time with a TZID
// the system or the Windows table knows (RFC 5545 § 3.3.5). False for a date, a floating time, a
// zone only the calendar's VTIMEZONE defines, or a value that does not read.
func instantOf(p Property) (time.Time, bool) {
	if strings.EqualFold(p.Param("VALUE"), "DATE") {
		return time.Time{}, false
	}
	at, form, ok := parseICalTime(p.Value)
	switch {
	case !ok || form == formDate:
		return time.Time{}, false
	case form == formUTC:
		return at, true
	}
	tzid, ok := p.LookupParam("TZID")
	if !ok {
		return time.Time{}, false
	}
	zone := model.ResolveZone(tzid, nil)
	if zone.Kind != model.ZoneIANA {
		return time.Time{}, false
	}
	wall := model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: at.Hour(), Minute: at.Minute(), Second: at.Second()}
	return model.Zoned(wall, zone.IANA).Instant(time.UTC, nil)
}

// recurrenceKey is an event's RECURRENCE-ID key; false when it has none.
func recurrenceKey(event Component) (string, bool) {
	p, ok := event.First("RECURRENCE-ID")
	if !ok {
		return "", false
	}
	return key(&p)
}

// override is the VEVENT for one occurrence.
func override(calendar Component, recurrenceID Property) (Component, bool) {
	i := overrideIndex(calendar, &recurrenceID)
	if i < 0 {
		return Component{}, false
	}
	return calendar.Components[i], true
}

// overrideIndex is the place of the VEVENT whose RECURRENCE-ID is recurrenceID's (the series
// for nil); -1 for none.
func overrideIndex(calendar Component, recurrenceID *Property) int {
	wanted, hasWanted := key(recurrenceID)
	return slices.IndexFunc(calendar.Components, func(c Component) bool {
		k, ok := recurrenceKey(c)
		return c.Name == "VEVENT" && ok == hasWanted && k == wanted
	})
}

// sequence is SEQUENCE, 0 when absent or unreadable, never negative.
func sequence(event Component) int {
	p, _ := event.First("SEQUENCE")
	text := trimBlanks(p.Value)
	if utf8.RuneCountInString(text) > 20 {
		text = string([]rune(text)[:20])
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0
	}
	return min(max(n, 0), 1<<31-1)
}
