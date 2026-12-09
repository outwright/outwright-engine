// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// ProductID is the PRODID of a calendar object this app makes.
const ProductID = "-//Outwright//Outwright//EN"

// Write is Apply's calendar object as it goes to the server.
func Write(edit model.EventEdit, base *ical.Component, uid string, own []string) []byte {
	return ical.Write(Apply(edit, base, uid, own))
}

// Apply is the calendar object base (nil for none) with the owner's edit written into the events
// of uid. A create (or any edit with no object) makes a new VCALENDAR, with a fresh urn:uuid: UID
// when uid is empty. Only the properties the app shows are rewritten, and only when they changed;
// everything else (other VEVENTs, alarms not shown, X- properties, parameters, METHOD, DTSTAMP)
// stays as it came. An update raises SEQUENCE. ORGANIZER is set only when the event has
// attendees: the details' organizer when it is one of the account's addresses (own), else the
// account's own (own's first); an answer to an invitation is the PARTSTAT of the account's
// address it invites.
// A series' new time or rule removes its overridden occurrences and EXDATEs. base is not changed.
func Apply(edit model.EventEdit, base *ical.Component, uid string, own []string) ical.Component {
	organizer := organizerOf(edit, own)
	switch edit.Kind {
	case model.EditCreate, model.EditUpdate:
		if edit.Details == nil {
			if base == nil {
				return ical.Component{Name: "VCALENDAR"}
			}
			return *base
		}
		if base == nil {
			return created(*edit.Details, edit.Rule, uid, organizer)
		}
		if edit.Kind == model.EditUpdate && edit.Scope.Occurrence != nil {
			return overridden(*base, *edit.Details, *edit.Scope.Occurrence, uid, organizer)
		}
		return updated(*base, *edit.Details, edit.Rule, uid, organizer)
	case model.EditDelete:
		if base == nil {
			return ical.Component{Name: "VCALENDAR"}
		}
		return deleted(*base, edit.Scope, uid)
	default:
		if base == nil {
			return ical.Component{Name: "VCALENDAR"}
		}
		return invitee(edit, *base, uid, own)
	}
}

// organizerOf is the address the account organizes the edit's meeting as: the details' organizer
// when it is one of own, else own's first ("" for none).
func organizerOf(edit model.EventEdit, own []string) string {
	if edit.Details != nil {
		for _, o := range own {
			if strings.EqualFold(edit.Details.Organizer, o) {
				return o
			}
		}
	}
	if len(own) == 0 {
		return ""
	}
	return own[0]
}

// withOwnComponents is c with a slice of children of its own, so changing one leaves c's.
func withOwnComponents(c ical.Component) ical.Component {
	c.Components = slices.Clone(c.Components)
	return c
}

func deleted(c ical.Component, scope model.EditScope, uid string) ical.Component {
	if scope.Occurrence != nil {
		return excluded(c, *scope.Occurrence, uid)
	}
	c = withOwnComponents(c)
	c.Components = slices.DeleteFunc(c.Components, func(e ical.Component) bool { return isEvent(e, uid) })
	return c
}

// newUID is a fresh urn:uuid: UID, a random (version 4) UUID.
func newUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func created(details model.EventDetails, rule *model.RecurrenceRule, uid, organizer string) ical.Component {
	if uid == "" {
		uid = newUID()
	}
	event := ical.Component{Name: "VEVENT", Properties: []ical.Property{
		ical.NewProperty("UID", uid), ical.NewProperty("DTSTAMP", utcText(time.Now())), ical.NewProperty("SEQUENCE", "0"),
	}}
	event = revised(event, nil, details, organizer)
	if rule != nil {
		event.Properties = append(slices.Clone(event.Properties), ical.NewProperty("RRULE", rule.String()))
	}
	return withZones(ical.Component{
		Name:       "VCALENDAR",
		Properties: []ical.Property{ical.NewProperty("VERSION", "2.0"), ical.NewProperty("PRODID", ProductID)},
		Components: []ical.Component{event},
	})
}

// ruleOf is the VEVENT's RRULE; nil without a readable one.
func ruleOf(event ical.Component) *model.RecurrenceRule {
	line, ok := event.First("RRULE")
	if !ok {
		return nil
	}
	rule, ok := model.ParseRule(line.Value)
	if !ok {
		return nil
	}
	return &rule
}

// sameRule is whether two rules say the same.
func sameRule(a, b *model.RecurrenceRule) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.String() == b.String()
}

func updated(c ical.Component, details model.EventDetails, rule *model.RecurrenceRule, uid, organizer string) ical.Component {
	index := slices.IndexFunc(c.Components, func(e ical.Component) bool { return isBase(e, uid) })
	if index < 0 {
		return c
	}
	zones := Zones(c)
	event := c.Components[index]
	old, hasOld := detailsOf(event, zones)
	var oldPtr *model.EventDetails
	if hasOld {
		oldPtr = &old
	}
	oldRule := ruleOf(event)
	next := revised(event, oldPtr, details, organizer)
	ruleChanged := !sameRule(rule, oldRule)
	if ruleChanged {
		var line []ical.Property
		if rule != nil {
			line = []ical.Property{ical.NewProperty("RRULE", rule.String())}
		}
		next = next.Replacing("RRULE", line...)
	}
	moved := !hasOld || old.Start != details.Start || old.End != details.End || ruleChanged
	if moved {
		next = next.Replacing("EXDATE")
	}
	result := withOwnComponents(c)
	result.Components[index] = bumped(next, oldPtr)
	if moved {
		result.Components = slices.DeleteFunc(result.Components, func(e ical.Component) bool {
			_, has := e.First("RECURRENCE-ID")
			return isEvent(e, uid) && has
		})
	} else {
		result = followed(result, old, details, uid, organizer)
	}
	return withZones(result)
}

// followed is every range's VEVENT of uid given the series' change in the fields it had as the
// series did.
func followed(c ical.Component, old, next model.EventDetails, uid, organizer string) ical.Component {
	zones := Zones(c)
	result := withOwnComponents(c)
	for i, event := range c.Components {
		if !isEvent(event, uid) || !isRange(event) {
			continue
		}
		held, ok := detailsOf(event, zones)
		if !ok {
			continue
		}
		following := held.Following(old, next)
		if sameDetails(following, held) {
			continue
		}
		result.Components[i] = bumped(revised(event, &held, following, organizer), &held)
	}
	return result
}

func isRange(event ical.Component) bool {
	line, ok := event.First("RECURRENCE-ID")
	return ok && strings.EqualFold(trimBlanks(line.Param("RANGE")), "THISANDFUTURE")
}

// overrideIndex is the VEVENT of uid for the occurrence at t that counts: the highest SEQUENCE,
// and on a tie the later one, as the expansion picks it; -1 for none.
func overrideIndex(c ical.Component, uid string, t model.EventTime, zones map[string]model.ZoneRules) int {
	best, bestSequence := -1, 0
	for i, event := range c.Components {
		if !isOverride(event, uid, t, zones) {
			continue
		}
		d, _ := detailsOf(event, zones)
		if best < 0 || d.Sequence >= bestSequence {
			best, bestSequence = i, d.Sequence
		}
	}
	return best
}

// detailsPtr is the VEVENT's details, nil when it has none.
func detailsPtr(event ical.Component, zones map[string]model.ZoneRules) *model.EventDetails {
	d, ok := detailsOf(event, zones)
	if !ok {
		return nil
	}
	return &d
}

// overridden is one occurrence changed: its RECURRENCE-ID event rewritten, or made from the
// series event.
func overridden(c ical.Component, details model.EventDetails, t model.EventTime, uid, organizer string) ical.Component {
	zones := Zones(c)
	if index := overrideIndex(c, uid, t, zones); index >= 0 {
		event := c.Components[index]
		old := detailsPtr(event, zones)
		// The occurrence changes alone: a range it started carries on from the next occurrence.
		changed := bumped(revised(withoutRange(event), old, details, organizer), old)
		var out []ical.Component
		for i, component := range c.Components {
			switch {
			case i == index:
				out = append(out, changed)
				if carried, ok := carriedFrom(c, t, uid); ok {
					out = append(out, carriedOn(event, carried))
				}
			case isOverride(component, uid, t, zones):
				// The lower SEQUENCEs' copies of the occurrence go, as a delete removes them.
			default:
				out = append(out, component)
			}
		}
		result := c
		result.Components = out
		return withZones(result)
	}
	baseIndex := slices.IndexFunc(c.Components, func(e ical.Component) bool { return isBase(e, uid) })
	if baseIndex < 0 {
		return c
	}
	base := c.Components[baseIndex]
	old := detailsPtr(base, zones)
	copied := bumped(revised(occurrenceCopy(base, t), old, details, organizer), old)
	return withZones(insertedAfterLast(c, copied, uid, baseIndex))
}

// occurrenceCopy is the series event as the override of the occurrence at t: without its rule
// and dates, with a RECURRENCE-ID.
func occurrenceCopy(base ical.Component, t model.EventTime) ical.Component {
	copied := base
	copied.Properties = slices.DeleteFunc(slices.Clone(base.Properties), func(p ical.Property) bool {
		return p.Name == "RRULE" || p.Name == "RDATE" || p.Name == "EXDATE" || p.Name == "EXRULE"
	})
	return copied.Replacing("RECURRENCE-ID", TimeProperty("RECURRENCE-ID", t))
}

// insertedAfterLast is c with event placed after the last VEVENT of uid (after fallback when
// there is none).
func insertedAfterLast(c ical.Component, event ical.Component, uid string, fallback int) ical.Component {
	last := fallback
	for i, e := range c.Components {
		if isEvent(e, uid) {
			last = i
		}
	}
	result := c
	result.Components = slices.Insert(slices.Clone(c.Components), last+1, event)
	return result
}

// excluded is one occurrence deleted: an EXDATE on the series event, and its override gone.
func excluded(c ical.Component, t model.EventTime, uid string) ical.Component {
	zones := Zones(c)
	index := slices.IndexFunc(c.Components, func(e ical.Component) bool { return isBase(e, uid) })
	if index < 0 {
		return c
	}
	result := withOwnComponents(c)
	base := c.Components[index]
	base.Properties = append(slices.Clone(base.Properties), TimeProperty("EXDATE", t))
	result.Components[index] = bumped(base, detailsPtr(base, zones))
	// A range the occurrence started carries on from the next occurrence.
	if carried, ok := carriedFrom(c, t, uid); ok {
		if ranged := overrideIndex(result, uid, t, zones); ranged >= 0 {
			result.Components[ranged] = carriedOn(result.Components[ranged], carried)
		}
	}
	result.Components = slices.DeleteFunc(result.Components, func(e ical.Component) bool { return isOverride(e, uid, t, zones) })
	return withZones(result)
}

// carriedFrom is the range that carries on when the occurrence at t, which started it, changes or
// goes alone.
func carriedFrom(c ical.Component, t model.EventTime, uid string) (model.EventOverride, bool) {
	for _, s := range Series(c) {
		if s.UID == uid {
			return model.RangeAfter(t, s, time.UTC)
		}
	}
	return model.EventOverride{}, false
}

// carriedOn is a range's own VEVENT moved on to the occurrence carried names, everything else
// kept.
func carriedOn(event ical.Component, carried model.EventOverride) ical.Component {
	line := TimeProperty("RECURRENCE-ID", carried.RecurrenceID)
	line.Params = append(line.Params, ical.Parameter{Name: "RANGE", Values: []string{"THISANDFUTURE"}})
	moved := event.Replacing("RECURRENCE-ID", line).Replacing("DTSTART", TimeProperty("DTSTART", carried.Details.Start))
	if _, ok := moved.First("DTEND"); ok {
		moved = moved.Replacing("DTEND", TimeProperty("DTEND", carried.Details.End))
	}
	return moved
}

func withoutRange(event ical.Component) ical.Component {
	line, ok := event.First("RECURRENCE-ID")
	if !ok {
		return event
	}
	line.Params = slices.DeleteFunc(slices.Clone(line.Params), func(p ical.Parameter) bool { return p.Name == "RANGE" })
	return event.Replacing("RECURRENCE-ID", line)
}

// isBase is whether the component is the series event of uid: its VEVENT without RECURRENCE-ID.
func isBase(c ical.Component, uid string) bool {
	_, has := c.First("RECURRENCE-ID")
	return isEvent(c, uid) && !has
}

func isEvent(c ical.Component, uid string) bool {
	if c.Name != "VEVENT" {
		return false
	}
	line, ok := c.First("UID")
	return ok && line.Value == uid
}

// isOverride is whether the component is the VEVENT of uid whose RECURRENCE-ID names t (the same
// instant, or the same value).
func isOverride(c ical.Component, uid string, t model.EventTime, zones map[string]model.ZoneRules) bool {
	if !isEvent(c, uid) {
		return false
	}
	line, ok := c.First("RECURRENCE-ID")
	if !ok {
		return false
	}
	held, ok := TimeOf(line, zones)
	if !ok {
		return false
	}
	if held == t {
		return true
	}
	first, ok1 := held.Instant(time.UTC, zones)
	second, ok2 := t.Instant(time.UTC, zones)
	return ok1 && ok2 && first.Equal(second)
}

func bumped(event ical.Component, old *model.EventDetails) ical.Component {
	next := 1
	if old != nil {
		next = old.Sequence + 1
	}
	return event.Replacing("SEQUENCE", ical.NewProperty("SEQUENCE", strconv.Itoa(next)))
}
