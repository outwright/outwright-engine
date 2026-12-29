// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// The owner's answer and own reminder on an invitation, written into its calendar object. Only
// the owner's PARTSTAT (ical.SettingPartstat) or the shown VALARM changes; SEQUENCE and
// everything else stay as the organiser wrote them.

// partstat is the iCalendar PARTSTAT of an answer; false for delegated, which the app does not
// write.
func partstat(r model.Response) (string, bool) {
	switch r {
	case model.ResponseNeedsAction:
		return "NEEDS-ACTION", true
	case model.ResponseAccepted:
		return "ACCEPTED", true
	case model.ResponseTentative:
		return "TENTATIVE", true
	case model.ResponseDeclined:
		return "DECLINED", true
	}
	return "", false
}

// invitee is an answer (the owner's, own being the account's addresses, or a guest's to the
// owner's meeting) or the own reminder written; any other edit leaves the object.
func invitee(edit model.EventEdit, c ical.Component, uid string, own []string) ical.Component {
	switch edit.Kind {
	case model.EditRespond:
		return answered(c, edit.Response, edit.Scope, invitedAs(c, own))
	case model.EditOwnReminder:
		return reminded(c, edit.Reminder, edit.Scope, uid)
	case model.EditGuestAnswer:
		if edit.Joins {
			var line *ical.Property
			if edit.Scope.Occurrence != nil {
				p := TimeProperty("RECURRENCE-ID", *edit.Scope.Occurrence)
				line = &p
			}
			c = ical.Joining(c, edit.Email, line)
		}
		return guestAnswered(c, edit.Response, edit.Scope, edit.Email)
	}
	return c
}

// answered is the answer for the whole event written on every VEVENT of it (it holds for each
// occurrence, as the store shows it); for one occurrence on its override, made from the series
// when there is none.
func answered(c ical.Component, response model.Response, scope model.EditScope, ownEmail ical.Own) ical.Component {
	answer, ok := partstat(response)
	if !ok {
		return c
	}
	if scope.Occurrence != nil {
		line := TimeProperty("RECURRENCE-ID", *scope.Occurrence)
		return ical.SettingPartstat(answer, c, ownEmail, &line)
	}
	result := ical.SettingPartstat(answer, c, ownEmail, nil)
	for _, event := range c.Components {
		if event.Name != "VEVENT" {
			continue
		}
		if line, ok := event.First("RECURRENCE-ID"); ok {
			result = ical.SettingPartstat(answer, result, ownEmail, &line)
		}
	}
	return result
}

// guestAnswered is a guest's answer to the owner's meeting: for one occurrence on its override,
// for the whole event on the series and on each override where the guest has not answered on
// their own.
func guestAnswered(c ical.Component, response model.Response, scope model.EditScope, guest string) ical.Component {
	answer, ok := partstat(response)
	if !ok {
		return c
	}
	if scope.Occurrence != nil {
		return answered(c, response, scope, ical.Own{guest})
	}
	result := ical.SettingPartstat(answer, c, ical.Own{guest}, nil)
	for _, event := range c.Components {
		if event.Name != "VEVENT" {
			continue
		}
		unanswered := slices.ContainsFunc(event.All("ATTENDEE"), func(p ical.Property) bool {
			held, has := p.LookupParam("PARTSTAT")
			return strings.EqualFold(address(p.Value), guest) && (!has || strings.EqualFold(held, "NEEDS-ACTION"))
		})
		if line, ok := event.First("RECURRENCE-ID"); ok && unanswered {
			result = ical.SettingPartstat(answer, result, ical.Own{guest}, &line)
		}
	}
	return result
}

// invitedAs is the account's address the invitation invites (in its first VEVENT, the first of
// own that is an ATTENDEE), as which the owner answers; all of own when none is.
func invitedAs(c ical.Component, own []string) ical.Own {
	for _, e := range c.Components {
		if e.Name != "VEVENT" {
			continue
		}
		attendees := e.All("ATTENDEE")
		for _, o := range own {
			if slices.ContainsFunc(attendees, func(p ical.Property) bool { return strings.EqualFold(address(p.Value), o) }) {
				return ical.Own{o}
			}
		}
		break
	}
	return ical.Own(own)
}

// reminded is the own reminder set on the series event (on every override when there is no
// series event), or on one occurrence: its override, made from the series (the occurrence's own
// time, nothing else changed, SEQUENCE kept) when there is none.
func reminded(c ical.Component, minutes *int, scope model.EditScope, uid string) ical.Component {
	result := withOwnComponents(c)
	if scope.Occurrence == nil {
		hasBase := slices.ContainsFunc(c.Components, func(e ical.Component) bool { return isBase(e, uid) })
		for i, e := range c.Components {
			if isEvent(e, uid) && (!hasBase || isBase(e, uid)) {
				result.Components[i] = alarmed(e, minutes)
			}
		}
		return result
	}
	t := *scope.Occurrence
	zones := Zones(c)
	if index := overrideIndex(c, uid, t, zones); index >= 0 {
		result.Components[index] = alarmed(c.Components[index], minutes)
		return result
	}
	baseIndex := slices.IndexFunc(c.Components, func(e ical.Component) bool { return isBase(e, uid) })
	if baseIndex < 0 {
		return c
	}
	var series *model.EventSeries
	for _, s := range Series(c) {
		if s.UID == uid {
			series = &s
			break
		}
	}
	if series == nil {
		return c
	}
	own, ok := model.OwnOverride(t, *series, time.UTC)
	if !ok {
		return c
	}
	base := c.Components[baseIndex]
	own.Details.Reminder = minutes
	copied := revised(occurrenceCopy(base, t), detailsPtr(base, zones), own.Details, "")
	return withZones(insertedAfterLast(c, copied, uid, baseIndex))
}
