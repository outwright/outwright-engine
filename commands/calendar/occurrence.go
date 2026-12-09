// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// An occurrence of a series is named on the wire by a token made from its RECURRENCE-ID and
// nothing else: a day (20261120), a floating time (20261120T090000), or the instant a time in a
// zone or in UTC names (20261120T080000Z). A zone's name is the calendar object's text (a TZID
// may say anything), so it is never in the token; the token is resolved back against the event.

const (
	tokenDay      = "20060102"
	tokenFloating = "20060102T150405"
	tokenInstant  = model.OccurrenceInstantLayout
)

// resolveSlack is how far either side of a token's instant the occurrences are looked for.
const resolveSlack = time.Minute

// tokens makes the occurrences' tokens of one answer, reading each series' zones once.
type tokens struct {
	d     Deps
	zones map[model.EventID]map[string]model.ZoneRules
}

func (d Deps) tokens() *tokens {
	return &tokens{d: d, zones: map[model.EventID]map[string]model.ZoneRules{}}
}

// of is the token of the event's occurrence; "" for an event that is no series.
func (k *tokens) of(ctx context.Context, e model.CalendarEvent) string {
	r := e.Occurrence.RecurrenceID
	if r == nil || !e.IsSeries {
		return ""
	}
	var zones map[string]model.ZoneRules
	if r.Kind == model.TimeZoned {
		var held bool
		if zones, held = k.zones[e.ID]; !held {
			if series, err := k.d.DAV.Series(ctx, e.ID); err == nil {
				zones = series.Zones
			}
			k.zones[e.ID] = zones
		}
	}
	return model.OccurrenceToken(*r, k.d.DAV.Zone(), zones)
}

// occurrence is the RECURRENCE-ID of the event's occurrence a token names: a day or a floating
// time as it is, an instant matched against the event's changed occurrences, its own times and
// those laid out at it (in UTC when none is). A token no list gave is resolve_failed.
func (d Deps) occurrence(ctx context.Context, id model.EventID, token string) (model.EventTime, error) {
	bad := commands.Fail(protocol.CodeResolveFailed, "the occurrence is not one a list gave")
	switch len(token) {
	case len(tokenDay):
		t, err := time.Parse(tokenDay, token)
		if err != nil {
			return model.EventTime{}, bad
		}
		return model.DateOnly(t.Year(), int(t.Month()), t.Day()), nil
	case len(tokenFloating):
		t, err := time.Parse(tokenFloating, token)
		if err != nil {
			return model.EventTime{}, bad
		}
		return model.Floating(model.CivilTime{Year: t.Year(), Month: int(t.Month()), Day: t.Day(), Hour: t.Hour(), Minute: t.Minute(),
			Second: t.Second()}), nil
	case len(tokenInstant):
	default:
		return model.EventTime{}, bad
	}
	at, err := time.Parse(tokenInstant, token)
	if err != nil {
		return model.EventTime{}, bad
	}
	series, err := d.DAV.Series(ctx, id)
	if err != nil {
		return model.EventTime{}, failure(err)
	}
	phone := d.DAV.Zone()
	var candidates []model.EventTime
	for _, o := range series.Overrides {
		candidates = append(candidates, o.RecurrenceID)
	}
	// The series laid out without its changes puts each occurrence at its own time, also one a
	// range of THISANDFUTURE moved elsewhere.
	plain := series
	plain.Overrides = nil
	for _, o := range model.Occurrences(plain, at.Add(-resolveSlack), at.Add(resolveSlack), phone) {
		if o.RecurrenceID != nil {
			candidates = append(candidates, *o.RecurrenceID)
		}
	}
	laid, err := d.DAV.Occurrences(ctx, at.Add(-resolveSlack), at.Add(resolveSlack), nil)
	if err != nil {
		return model.EventTime{}, failure(err)
	}
	for _, e := range laid {
		if e.ID == id && e.Occurrence.RecurrenceID != nil {
			candidates = append(candidates, *e.Occurrence.RecurrenceID)
		}
	}
	for _, c := range candidates {
		if model.OccurrenceToken(c, phone, series.Zones) == token {
			return c, nil
		}
	}
	return model.UTCTime(at), nil
}

// scopeOf is the occurrence param as an edit's scope of the event: the whole event when none is
// given.
func (d Deps) scopeOf(ctx context.Context, id model.EventID, params map[string]string) (model.EditScope, error) {
	token := params["occurrence"]
	if token == "" {
		return model.EditScope{}, nil
	}
	t, err := d.occurrence(ctx, id, token)
	if err != nil {
		return model.EditScope{}, err
	}
	return model.EditScope{Occurrence: &t}, nil
}
