// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The owner's edits as Graph event JSON (GraphEventMapping+Writing.swift).

// GraphHeld is Graph's version of an event as held: what a write is compared against.
type GraphHeld struct {
	Base *model.EventDetails
	Rule *model.RecurrenceRule
}

// GraphBody is the JSON to send for d (with rule, for a series or a new event). Over a held server
// copy only what differs from it goes, so an unedited HTML body and unedited attendees (and their
// invitations) are left alone; with none (a create), everything goes. Times are written as wall
// time in the event's zone by its Windows name (else its IANA id, else UTC). A recurrence taken
// away is sent as null.
func GraphBody(d model.EventDetails, rule *model.RecurrenceRule, held *GraphHeld, phone *time.Location) map[string]any {
	var old *model.EventDetails
	var oldRule *model.RecurrenceRule
	if held != nil {
		old, oldRule = held.Base, held.Rule
	}
	body := map[string]any{}
	changed := func(was func(model.EventDetails) string, now string) bool {
		return old == nil || !sameText(was(*old), now)
	}
	if changed(func(o model.EventDetails) string { return o.Title }, d.Title) {
		body["subject"] = d.Title
	}
	if changed(func(o model.EventDetails) string { return o.Notes }, d.Notes) {
		body["body"] = map[string]any{"contentType": "text", "content": d.Notes}
	}
	if changed(func(o model.EventDetails) string { return o.Place }, d.Place) {
		body["location"] = map[string]any{"displayName": d.Place}
	}
	zone := graphZoneName(d.Start, phone)
	moved := old == nil || old.Start != d.Start || old.End != d.End
	if moved {
		body["start"] = graphTimeJSON(d.Start, zone)
		body["end"] = graphTimeJSON(d.End, graphZoneName(d.End, phone))
		body["isAllDay"] = d.Start.IsDate()
	}
	var oldReminder *int
	if old != nil {
		oldReminder = old.Reminder
	}
	if held == nil || !sameReminder(oldReminder, d.Reminder) {
		body["isReminderOn"] = d.Reminder != nil
		if d.Reminder != nil {
			body["reminderMinutesBeforeStart"] = *d.Reminder
		}
	}
	if held == nil || old == nil || old.ShowAs != d.ShowAs {
		body["showAs"] = [...]string{"busy", "free", "tentative", "oof"}[min(max(int(d.ShowAs), 0), 3)]
	}
	wasPrivate := old != nil && held != nil && old.IsPrivate
	if wasPrivate != d.IsPrivate {
		body["sensitivity"] = "normal"
		if d.IsPrivate {
			body["sensitivity"] = "private"
		}
	}
	attendeesChanged := old == nil || !samePeople(old.Attendees, d.Attendees)
	if attendeesChanged && !(old == nil && len(d.Attendees) == 0) {
		list := []any{}
		for _, a := range d.Attendees {
			list = append(list, graphAttendeeJSON(a))
		}
		body["attendees"] = list
	}
	if !reflect.DeepEqual(rule, oldRule) || (moved && rule != nil) {
		var pattern map[string]any
		ok := false
		if rule != nil {
			pattern, ok = graphRecurrence(*rule, d.Start, zone)
		}
		switch {
		case ok:
			body["recurrence"] = pattern
		case oldRule != nil:
			body["recurrence"] = nil
		}
	}
	return body
}

// GraphCanHold is whether Graph's patterns hold rule for a series starting at start.
func GraphCanHold(rule model.RecurrenceRule, start model.EventTime) bool {
	_, ok := graphRecurrence(rule, start, "UTC")
	return ok
}

func graphAttendeeJSON(a model.Attendee) map[string]any {
	kind := "required"
	switch a.Role {
	case "OPT-PARTICIPANT":
		kind = "optional"
	case "NON-PARTICIPANT":
		kind = "resource"
	}
	address := map[string]any{"address": a.Email}
	if a.Name != "" {
		address["name"] = a.Name
	}
	return map[string]any{"emailAddress": address, "type": kind}
}

// samePeople is whether two attendee lists are the same as Graph is sent them: the same people, in
// the same order, by address (without case), name and kind. Their answers are theirs: an organiser
// never sends one, so lists differing only by answers are the same.
func samePeople(a, b []model.Attendee) bool {
	return slices.EqualFunc(a, b, func(x, y model.Attendee) bool {
		return strings.EqualFold(x.Email, y.Email) && x.Name == y.Name && graphAttendeeJSON(x)["type"] == graphAttendeeJSON(y)["type"]
	})
}

// graphZoneName is the zone a time is written in, as Exchange names it.
func graphZoneName(t model.EventTime, phone *time.Location) string {
	iana := ""
	switch t.Kind {
	case model.TimeZoned:
		iana = t.Zone
	case model.TimeDate, model.TimeFloating:
		if phone == nil {
			phone = time.Local
		}
		iana = phone.String()
	default:
		return "UTC"
	}
	if name, ok := model.WindowsName(iana); ok {
		return name
	}
	return iana
}

func graphTimeJSON(t model.EventTime, zone string) map[string]any {
	w := t.Wall
	switch t.Kind {
	case model.TimeDate:
		w = model.CivilTime{Year: w.Year, Month: w.Month, Day: w.Day}
	case model.TimeUTC:
		at := time.Unix(t.UTC, 0).UTC()
		w = model.CivilTime{Year: at.Year(), Month: int(at.Month()), Day: at.Day(), Hour: at.Hour(), Minute: at.Minute(), Second: at.Second()}
	}
	text := fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d", w.Year, w.Month, w.Day, w.Hour, w.Minute, w.Second)
	return map[string]any{"dateTime": text, "timeZone": zone}
}
