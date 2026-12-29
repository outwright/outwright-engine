// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
)

// Between Graph's event JSON and the series the calendar keeps (GraphEventMapping.swift). Times
// come as the instant Graph names and are held as wall time in the event's own zone
// (originalStartTimeZone), so a series keeps its local hour across daylight saving; an unknown
// zone keeps them in UTC. Nothing is trusted to have its type: a wrong one reads as absent.

const (
	graphMaxText      = 64 * 1024
	graphMaxAttendees = 500
	graphMaxDates     = 5_000
)

// GraphSeries is the series an event's JSON says (a single event, or a series master with its
// exceptions and cancelled occurrences); false when it is not one, or its times or pattern
// cannot be read. On an invitation, the answer of the account's address (own) is the copy's responseStatus (Graph leaves
// the invitee's own status in the attendee list unset).
func GraphSeries(data []byte, own []string) (model.EventSeries, bool) {
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return model.EventSeries{}, false
	}
	id, ok := graphText(object["id"], 1024)
	if !ok || id == "" {
		return model.EventSeries{}, false
	}
	base, ok := graphDetails(object, nil, own)
	if !ok {
		return model.EventSeries{}, false
	}
	uid := id
	if ical, ok := graphText(object["iCalUId"], 4096); ok && ical != "" {
		uid = graphUID(ical)
	}
	series := model.EventSeries{UID: uid, Base: &base}
	recurrence, ok := object["recurrence"].(map[string]any)
	if !ok {
		return series, true
	}
	rule, ok := graphRule(recurrence)
	if !ok {
		return model.EventSeries{}, false
	}
	series.Rule = rule
	zone, _ := graphZoneID(object["originalStartTimeZone"])
	exceptions, _ := object["exceptionOccurrences"].([]any)
	for _, e := range exceptions[:min(len(exceptions), graphMaxDates)] {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		details, ok := graphDetails(entry, object, own)
		original, okStart := graph.Instant(entry["originalStart"])
		if !ok || !okStart {
			continue
		}
		series.Overrides = append(series.Overrides, model.EventOverride{RecurrenceID: graphSameKind(base.Start, original, zone), Details: details})
	}
	cancelled, _ := object["cancelledOccurrences"].([]any)
	for _, c := range cancelled[:min(len(cancelled), graphMaxDates)] {
		text, ok := c.(string)
		if !ok || len(text) > 2048 || len(text) < 10 {
			continue
		}
		day, ok := graphDate(text[len(text)-10:])
		if !ok {
			continue
		}
		if exdate, ok := graphOn(day, base.Start); ok {
			series.ExDates = append(series.ExDates, exdate)
		}
	}
	return series, true
}

// graphDetails is what one event (a single one, a master or an exception) says; false without
// readable times. An exception that names no zone of its own is in its series' (zoneOf).
func graphDetails(object, zoneOf map[string]any, own []string) (model.EventDetails, bool) {
	allDay, _ := object["isAllDay"].(bool)
	startZone, ok := graphZoneID(object["originalStartTimeZone"])
	if !ok {
		startZone, _ = graphZoneID(zoneOf["originalStartTimeZone"])
	}
	endZone, ok := graphZoneID(object["originalEndTimeZone"])
	if !ok {
		if endZone, ok = graphZoneID(zoneOf["originalEndTimeZone"]); !ok {
			endZone = startZone
		}
	}
	start, ok1 := graphEventTime(object["start"], allDay, startZone)
	end, ok2 := graphEventTime(object["end"], allDay, endZone)
	if !ok1 || !ok2 {
		return model.EventDetails{}, false
	}
	body, _ := object["body"].(map[string]any)
	location, _ := object["location"].(map[string]any)
	d := model.EventDetails{Start: start, End: end}
	d.Title, _ = graphText(object["subject"], graphMaxText)
	d.Place, _ = graphText(location["displayName"], graphMaxText)
	d.Notes, _ = graphText(body["content"], graphMaxText)
	if meeting, ok := object["onlineMeeting"].(map[string]any); ok {
		if raw, ok := meeting["joinUrl"].(string); ok {
			d.JoinURL, _ = model.JoinLink(raw)
		}
	}
	if on, _ := object["isReminderOn"].(bool); on {
		if minutes, ok := graphInt(object["reminderMinutesBeforeStart"]); ok {
			minutes = min(max(minutes, 0), 40_320)
			d.Reminder = &minutes
		}
	}
	isOrganizer, _ := object["isOrganizer"].(bool)
	organizer, _ := object["organizer"].(map[string]any)
	address, _ := organizer["emailAddress"].(map[string]any)
	if text, ok := graphText(address["address"], 512); ok && !isOrganizer {
		d.Organizer = text
	}
	attendees, _ := object["attendees"].([]any)
	for _, a := range attendees[:min(len(attendees), graphMaxAttendees)] {
		if attendee, ok := graphAttendee(a); ok {
			d.Attendees = append(d.Attendees, attendee)
			if p, ok := graphProposal(a, attendee.Email, startZone); ok && isOrganizer {
				d.Proposals = append(d.Proposals, p)
			}
		}
	}
	// A proposal goes with an answer, so an organiser who asked for none gets no proposal either.
	allowed, ok := object["allowNewTimeProposals"].(bool)
	wanted, said := object["responseRequested"].(bool)
	if (ok && !allowed) || (said && !wanted) {
		d.NoProposals = true
	}
	if !isOrganizer && len(own) > 0 {
		if response, ok := graphOwnResponse(object["responseStatus"]); ok {
			graphAnswer(&d, response, own)
		}
	}
	showAs, _ := object["showAs"].(string)
	if cancelled, _ := object["isCancelled"].(bool); cancelled {
		d.Status = model.StatusCancelled
	} else if showAs == "tentative" {
		d.Status = model.StatusTentative
	}
	switch showAs {
	case "free":
		d.ShowAs = model.ShowAsFree
	case "tentative":
		d.ShowAs = model.ShowAsTentative
	case "oof":
		d.ShowAs = model.ShowAsAway
	default:
		// workingElsewhere, unknown and absent: the time is taken.
		d.ShowAs = model.ShowAsBusy
	}
	sensitivity, _ := object["sensitivity"].(string)
	d.IsPrivate = sensitivity == "private" || sensitivity == "confidential"
	return d, true
}

// graphProposal is an attendee's proposedNewTime (Graph keeps it on the organiser's event): the
// guest's proposal; false for none, or one whose times do not read or do not make a meeting.
func graphProposal(v any, guest, zone string) (model.GuestProposal, bool) {
	object, _ := v.(map[string]any)
	slot, ok := object["proposedNewTime"].(map[string]any)
	if !ok {
		return model.GuestProposal{}, false
	}
	start, ok1 := graphEventTime(slot["start"], false, zone)
	end, ok2 := graphEventTime(slot["end"], false, zone)
	if !ok1 || !ok2 || !Proposable(start, end, time.UTC) {
		return model.GuestProposal{}, false
	}
	return model.GuestProposal{Guest: strings.ToLower(guest), EventProposal: model.EventProposal{Start: start, End: end}}, true
}

// graphOwnResponse is the invitee's own answer in a responseStatus; false when there is none to
// read.
func graphOwnResponse(v any) (model.Response, bool) {
	status, _ := v.(map[string]any)
	switch status["response"] {
	case "accepted":
		return model.ResponseAccepted, true
	case "tentativelyAccepted":
		return model.ResponseTentative, true
	case "declined":
		return model.ResponseDeclined, true
	case "none", "notResponded":
		return model.ResponseNeedsAction, true
	}
	return 0, false
}

// graphAnswer sets the account's answer on its attendee entry: the first of its addresses (own)
// the list has. An entry the list lacks is added (for the account's own address) only for an
// answer given: someone else's event in a shared calendar says "none" too, and is no invitation.
func graphAnswer(d *model.EventDetails, response model.Response, own []string) {
	if me, ok := model.OwnAttendee(*d, own); ok {
		for i := range d.Attendees {
			if strings.EqualFold(d.Attendees[i].Email, me.Email) {
				d.Attendees[i].Response = response
			}
		}
		return
	}
	if response != model.ResponseNeedsAction {
		d.Attendees = append(d.Attendees, model.Attendee{Email: own[0], Response: response, Role: "REQ-PARTICIPANT"})
	}
}

func graphAttendee(v any) (model.Attendee, bool) {
	object, _ := v.(map[string]any)
	email, _ := object["emailAddress"].(map[string]any)
	address, ok := graphText(email["address"], 512)
	if !ok || address == "" {
		return model.Attendee{}, false
	}
	a := model.Attendee{Email: address, Response: model.ResponseNeedsAction, Role: "REQ-PARTICIPANT"}
	a.Name, _ = graphText(email["name"], 512)
	status, _ := object["status"].(map[string]any)
	switch status["response"] {
	case "accepted", "organizer":
		a.Response = model.ResponseAccepted
	case "tentativelyAccepted":
		a.Response = model.ResponseTentative
	case "declined":
		a.Response = model.ResponseDeclined
	}
	switch object["type"] {
	case "optional":
		a.Role = "OPT-PARTICIPANT"
	case "resource":
		a.Role = "NON-PARTICIPANT"
	}
	return a, true
}

// graphEventTime is a Graph DateTimeTimeZone as the event holds it: an all-day date, wall time in
// zone, or UTC.
func graphEventTime(v any, allDay bool, zone string) (model.EventTime, bool) {
	object, _ := v.(map[string]any)
	w, ok := graphWallTime(object["dateTime"])
	if !ok {
		return model.EventTime{}, false
	}
	source := time.UTC
	if name, ok := graphZoneID(object["timeZone"]); ok {
		if loc, err := time.LoadLocation(name); err == nil {
			source = loc
		}
	}
	instant := time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, source)
	own, known := (*time.Location)(nil), false
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			own, known = loc, true
		}
	}
	if allDay {
		if !known {
			// Midnight in a zone not known here: the nearest midnight UTC is that day's (offsets
			// within twelve hours of UTC).
			day := math.Round(float64(instant.Unix())/86_400) * 86_400
			at := time.Unix(int64(day), 0).UTC()
			return model.DateOnly(at.Year(), int(at.Month()), at.Day()), true
		}
		at := instant.In(own)
		return model.DateOnly(at.Year(), int(at.Month()), at.Day()), true
	}
	if !known {
		return model.UTCTime(instant), true
	}
	at := instant.In(own)
	return model.Zoned(model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: at.Hour(),
		Minute: at.Minute(), Second: at.Second()}, zone), true
}

// graphWallTime is "yyyy-MM-ddTHH:mm:ss" with up to seven fraction digits, as wall time.
func graphWallTime(v any) (model.CivilTime, bool) {
	text, ok := v.(string)
	if !ok || len(text) > 40 {
		return model.CivilTime{}, false
	}
	bare, _, _ := strings.Cut(text, ".")
	date, clock, ok := strings.Cut(bare, "T")
	if !ok || strings.Contains(clock, "T") {
		return model.CivilTime{}, false
	}
	d := strings.Split(date, "-")
	c := strings.Split(clock, ":")
	if len(d) != 3 || len(c) != 3 {
		return model.CivilTime{}, false
	}
	var n [6]int
	for i, part := range append(d, c...) {
		v, ok := digits(part)
		if !ok {
			return model.CivilTime{}, false
		}
		n[i] = v
	}
	if n[0] < 1 || n[0] > 9999 || n[1] < 1 || n[1] > 12 || n[2] < 1 || n[2] > 31 || n[3] > 23 || n[4] > 59 || n[5] > 60 {
		return model.CivilTime{}, false
	}
	return model.CivilTime{Year: n[0], Month: n[1], Day: n[2], Hour: n[3], Minute: n[4], Second: n[5]}, true
}

// graphZoneID is the IANA id a Graph zone name (Windows or IANA) resolves to; false when unknown.
func graphZoneID(v any) (string, bool) {
	name, ok := v.(string)
	if !ok || name == "" || len(name) > 128 {
		return "", false
	}
	z := model.ResolveZone(name, nil)
	if z.Kind != model.ZoneIANA {
		return "", false
	}
	return z.IANA, true
}

// graphSameKind is an instant as the same kind of time as start (for a RECURRENCE-ID).
func graphSameKind(start model.EventTime, instant time.Time, zone string) model.EventTime {
	switch start.Kind {
	case model.TimeDate:
		loc := time.UTC
		if l, err := time.LoadLocation(zone); zone != "" && err == nil {
			loc = l
		}
		at := instant.In(loc)
		return model.DateOnly(at.Year(), int(at.Month()), at.Day())
	case model.TimeZoned:
		loc, err := time.LoadLocation(start.Zone)
		if err != nil {
			loc = time.Local
		}
		at := instant.In(loc)
		return model.Zoned(model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: at.Hour(),
			Minute: at.Minute(), Second: at.Second()}, start.Zone)
	}
	return model.UTCTime(instant)
}

// graphOn is the series' start moved to another day, its time of day kept.
func graphOn(day, start model.EventTime) (model.EventTime, bool) {
	if day.Kind != model.TimeDate {
		return model.EventTime{}, false
	}
	moved := func(w model.CivilTime) model.CivilTime {
		return model.CivilTime{Year: day.Wall.Year, Month: day.Wall.Month, Day: day.Wall.Day, Hour: w.Hour, Minute: w.Minute, Second: w.Second}
	}
	switch start.Kind {
	case model.TimeDate:
		return day, true
	case model.TimeZoned:
		return model.Zoned(moved(start.Wall), start.Zone), true
	case model.TimeFloating:
		return model.Floating(moved(start.Wall)), true
	case model.TimeUTC:
		// The series' zone is not known here, so the date names the occurrence in a clock up to
		// twelve hours off UTC: it is the one at the series' time of day nearest that date's
		// midnight.
		at := time.Unix(start.UTC, 0).UTC()
		midnight := time.Date(day.Wall.Year, time.Month(day.Wall.Month), day.Wall.Day, 0, 0, 0, 0, time.UTC)
		sameDay := midnight.Add(time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute + time.Duration(at.Second())*time.Second)
		nearest := sameDay
		for _, c := range []time.Time{sameDay.AddDate(0, 0, -1), sameDay.AddDate(0, 0, 1)} {
			if c.Sub(midnight).Abs() < nearest.Sub(midnight).Abs() {
				nearest = c
			}
		}
		return model.UTCTime(nearest), true
	}
	return model.EventTime{}, false
}

// graphText is a string, cut to limit characters; false when v is none.
func graphText(v any, limit int) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	if utf8.RuneCountInString(s) <= limit {
		return s, true
	}
	n := 0
	for i := range s {
		if n == limit {
			return s[:i], true
		}
		n++
	}
	return s, true
}
