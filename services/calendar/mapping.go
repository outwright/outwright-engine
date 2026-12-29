// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// listCap is the RDATE and EXDATE values read per series.
const listCap = 5_000

// ErrNoEvent is a calendar object that reads, with no event in it to keep.
var ErrNoEvent = errors.New("calendar: the object holds no event")

// EventFrom is the first series of a calendar object as the server gave it.
func EventFrom(object []byte) (model.EventSeries, error) {
	c, err := ical.Read(object)
	if err != nil {
		return model.EventSeries{}, err
	}
	found := Series(c)
	if len(found) == 0 {
		return model.EventSeries{}, ErrNoEvent
	}
	return found[0], nil
}

// Series is the calendar object's events, one series per UID in the order first seen. The VEVENT
// without RECURRENCE-ID is the series event; the others are its overridden occurrences, of this
// and every later occurrence when RANGE=THISANDFUTURE (the obsolete THISANDPRIOR is read as no
// range). TZIDs resolve through the object's VTIMEZONEs. A VEVENT without a UID or a readable
// DTSTART is left out.
func Series(c ical.Component) []model.EventSeries {
	zones := Zones(c)
	var order []string
	found := map[string]*model.EventSeries{}
	for _, event := range c.Components {
		if event.Name != "VEVENT" {
			continue
		}
		uidLine, ok := event.First("UID")
		if !ok || uidLine.Value == "" {
			continue
		}
		details, ok := detailsOf(event, zones)
		if !ok {
			continue
		}
		uid := uidLine.Value
		series, seen := found[uid]
		if !seen {
			series = &model.EventSeries{UID: uid, Zones: zones}
			found[uid] = series
			order = append(order, uid)
		}
		if recurrence, ok := event.First("RECURRENCE-ID"); ok {
			if at, ok := TimeOf(recurrence, zones); ok {
				ranged := strings.EqualFold(trimBlanks(recurrence.Param("RANGE")), "THISANDFUTURE")
				series.Overrides = append(series.Overrides, model.EventOverride{RecurrenceID: at, Details: details, ThisAndFuture: ranged})
			}
		} else if series.Base == nil {
			series.Base = &details
			if line, ok := event.First("RRULE"); ok {
				if rule, ok := model.ParseRule(line.Value); ok {
					series.Rule = &rule
				}
			}
			for _, line := range event.All("RDATE") {
				series.RDates = append(series.RDates, times(line, zones, listCap)...)
			}
			for _, line := range event.All("EXDATE") {
				series.ExDates = append(series.ExDates, times(line, zones, listCap)...)
			}
		}
	}
	out := make([]model.EventSeries, 0, len(order))
	for _, uid := range order {
		out = append(out, *found[uid])
	}
	return out
}

// text is a TEXT property's text; empty when there is none.
func text(c ical.Component, name string) string {
	p, _ := c.First(name)
	return p.Text()
}

// detailsOf is what one VEVENT says; false without a readable DTSTART.
func detailsOf(event ical.Component, zones map[string]model.ZoneRules) (model.EventDetails, bool) {
	startLine, ok := event.First("DTSTART")
	if !ok {
		return model.EventDetails{}, false
	}
	start, ok := TimeOf(startLine, zones)
	if !ok {
		return model.EventDetails{}, false
	}
	d := model.EventDetails{
		Title: text(event, "SUMMARY"), Place: text(event, "LOCATION"), Notes: text(event, "DESCRIPTION"),
		Start: start, End: endOf(event, start, zones), Reminder: reminderOf(event), JoinURL: joinOf(event), NoProposals: ical.DisallowsCounter(event),
	}
	if organizer, ok := event.First("ORGANIZER"); ok {
		d.Organizer = address(organizer.Value)
	}
	for _, line := range event.All("ATTENDEE") {
		d.Attendees = append(d.Attendees, attendee(line))
	}
	switch status, _ := event.First("STATUS"); strings.ToUpper(status.Value) {
	case "TENTATIVE":
		d.Status = model.StatusTentative
	case "CANCELLED":
		d.Status = model.StatusCancelled
	}
	d.ShowAs = showAs(event)
	privacy, _ := event.First("CLASS")
	switch strings.ToUpper(trimBlanks(privacy.Value)) {
	case "PRIVATE", "CONFIDENTIAL":
		d.IsPrivate = true
	}
	if line, ok := event.First("SEQUENCE"); ok {
		if n, err := strconv.Atoi(trimBlanks(line.Value)); err == nil {
			d.Sequence = min(max(n, 0), 1_000_000)
		}
	}
	return d, true
}

// joinOf is the link that joins the event's online meeting: the first CONFERENCE (RFC 7986 §
// 5.11) for video or audio, else the first that is a web link, else Google's X-GOOGLE-CONFERENCE,
// else Teams' X-MICROSOFT-SKYPETEAMSMEETINGURL; "" for none.
func joinOf(event ical.Component) string {
	first := ""
	for _, p := range event.All("CONFERENCE") {
		link, ok := model.JoinLink(p.Value)
		if !ok {
			continue
		}
		features, _ := p.LookupParam("FEATURE")
		for _, f := range strings.Split(features, ",") {
			if f = strings.ToUpper(trimBlanks(f)); f == "VIDEO" || f == "AUDIO" {
				return link
			}
		}
		if first == "" {
			first = link
		}
	}
	if first != "" {
		return first
	}
	for _, name := range []string{"X-GOOGLE-CONFERENCE", "X-MICROSOFT-SKYPETEAMSMEETINGURL"} {
		if p, ok := event.First(name); ok {
			if link, ok := model.JoinLink(p.Value); ok {
				return link
			}
		}
	}
	return ""
}

// busyStatus is the vendor property that says tentative and away, which TRANSP cannot.
const busyStatus = "X-MICROSOFT-CDO-BUSYSTATUS"

// showAs is X-MICROSOFT-CDO-BUSYSTATUS where it says one of its four values (the only common
// carrier of tentative and away), else TRANSP (RFC 5545 › 3.8.2.7).
func showAs(event ical.Component) model.ShowAs {
	status, _ := event.First(busyStatus)
	switch strings.ToUpper(trimBlanks(status.Value)) {
	case "BUSY":
		return model.ShowAsBusy
	case "FREE":
		return model.ShowAsFree
	case "TENTATIVE":
		return model.ShowAsTentative
	case "OOF":
		return model.ShowAsAway
	}
	if transp, _ := event.First("TRANSP"); strings.EqualFold(trimBlanks(transp.Value), "TRANSPARENT") {
		return model.ShowAsFree
	}
	return model.ShowAsBusy
}

// endOf is DTEND, else DTSTART plus DURATION, else a day for an all-day event and no time at all
// for one with a time.
func endOf(event ical.Component, start model.EventTime, zones map[string]model.ZoneRules) model.EventTime {
	if line, ok := event.First("DTEND"); ok {
		if end, ok := TimeOf(line, zones); ok {
			return end
		}
	}
	if line, ok := event.First("DURATION"); ok {
		if days, seconds, ok := durationParts(line.Value); ok && days >= 0 && seconds >= 0 {
			return adding(days, seconds, start, zones)
		}
	}
	if start.IsDate() {
		return adding(1, 0, start, zones)
	}
	return start
}

// systemZone is the system's zone of an IANA id; the empty name and "Local" name none.
func systemZone(id string) (*time.Location, bool) {
	if id == "" || id == "Local" || len(id) > 128 || strings.ContainsAny(id, "\\\x00") {
		return nil, false
	}
	loc, err := time.LoadLocation(id)
	return loc, err == nil
}

// adding is the time days calendar days later, then seconds of real time later. A date moves by
// whole days. A zoned time keeps its zone when the system knows it, else becomes UTC; a floating
// time has no zone to count real time in, so its seconds move the wall clock.
func adding(days int, seconds int64, t model.EventTime, zones map[string]model.ZoneRules) model.EventTime {
	switch t.Kind {
	case model.TimeDate:
		moved := civilUTC(t.Wall).AddDate(0, 0, days)
		return model.DateOnly(moved.Year(), int(moved.Month()), moved.Day())
	case model.TimeFloating:
		return model.Floating(movedWall(t.Wall, int64(days)*86_400+seconds))
	case model.TimeZoned:
		shifted := model.Zoned(movedWall(t.Wall, int64(days)*86_400), t.Zone)
		if seconds == 0 {
			return shifted
		}
		instant, ok := shifted.Instant(time.UTC, zones)
		if !ok {
			return shifted
		}
		end := instant.Add(time.Duration(seconds) * time.Second)
		loc, ok := systemZone(t.Zone)
		if !ok {
			return model.UTCTime(end)
		}
		local := model.Zoned(civilOf(end.In(loc)), t.Zone)
		// A wall time the clock shows twice (the hour put back) reads as its first pass: an end in
		// the second stays the exact instant.
		if at, ok := local.Instant(time.UTC, zones); ok && at.Equal(end) {
			return local
		}
		return model.UTCTime(end)
	default:
		return model.UTCTime(time.Unix(t.UTC, 0).Add(time.Duration(int64(days)*86_400+seconds) * time.Second))
	}
}

// movedWall is a wall time moved by seconds on a clock without changes.
func movedWall(w model.CivilTime, seconds int64) model.CivilTime {
	return civilOf(civilUTC(w).Add(time.Duration(seconds) * time.Second))
}

// reminderOf is the minutes before the start of the first alarm set relative to the start and
// not after it. Absolute alarms and alarms after the start or relative to the end are kept but
// not shown.
func reminderOf(event ical.Component) *int {
	for _, alarm := range event.Components {
		if minutes, ok := alarmMinutes(alarm); ok {
			return &minutes
		}
	}
	return nil
}

func alarmMinutes(alarm ical.Component) (int, bool) {
	if alarm.Name != "VALARM" {
		return 0, false
	}
	trigger, ok := alarm.First("TRIGGER")
	if !ok {
		return 0, false
	}
	if v, ok := trigger.LookupParam("VALUE"); ok && !strings.EqualFold(v, "DURATION") {
		return 0, false
	}
	if r, ok := trigger.LookupParam("RELATED"); ok && !strings.EqualFold(r, "START") {
		return 0, false
	}
	seconds, ok := duration(trigger.Value)
	if !ok || seconds > 0 {
		return 0, false
	}
	return int(-seconds / 60), true
}

// address is the address of a mailto: value.
func address(value string) string {
	text := trimBlanks(value)
	if len(text) >= 7 && strings.EqualFold(text[:7], "mailto:") {
		return text[7:]
	}
	return text
}

func attendee(line ical.Property) model.Attendee {
	a := model.Attendee{Email: address(line.Value), Name: line.Param("CN"), Role: "REQ-PARTICIPANT",
		RSVP: strings.EqualFold(line.Param("RSVP"), "TRUE")}
	switch strings.ToUpper(line.Param("PARTSTAT")) {
	case "ACCEPTED":
		a.Response = model.ResponseAccepted
	case "TENTATIVE":
		a.Response = model.ResponseTentative
	case "DECLINED":
		a.Response = model.ResponseDeclined
	case "DELEGATED":
		a.Response = model.ResponseDelegated
	}
	if role, ok := line.LookupParam("ROLE"); ok {
		a.Role = strings.ToUpper(role)
	}
	return a
}
