// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// pairedCalendar is a calendar the server lists, with its id here.
type pairedCalendar struct {
	remote dav.Calendar
	local  model.CalendarID
}

// listCalendars stores the server's calendars that hold events, and pairs each with its id here.
// Whether the server schedules for the account (RFC 6638 › 2) is kept with them; when it could not
// be told this round, the last answer stands.
func (s *Syncer) listCalendars(ctx context.Context, client *dav.CalDAV) ([]pairedCalendar, error) {
	all, err := client.Calendars(ctx)
	if err != nil {
		return nil, davErr(err)
	}
	var remote []dav.Calendar
	for _, c := range all {
		if c.HoldsEvents {
			remote = append(remote, c)
		}
	}
	if schedules, err := client.Schedules(ctx); err == nil {
		if err := s.store.SetServerSchedules(ctx, s.account.ID, schedules); err != nil {
			return nil, storeErr(err)
		}
	}
	listings := make([]store.CalendarListing, 0, len(remote))
	for _, c := range remote {
		listings = append(listings, store.CalendarListing{Href: c.Href.String(), Name: c.Name, Color: colorOf(c.Color), IsReadOnly: c.ReadOnly})
	}
	if err := s.store.ReplaceCalendars(ctx, s.account.ID, listings); err != nil {
		return nil, storeErr(err)
	}
	local, err := s.store.Calendars(ctx, s.account.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	ids := map[string]model.CalendarID{}
	for _, c := range local {
		if _, seen := ids[c.Href]; !seen {
			ids[c.Href] = c.ID
		}
	}
	var paired []pairedCalendar
	for _, c := range remote {
		if id, ok := ids[c.Href.String()]; ok {
			paired = append(paired, pairedCalendar{remote: c, local: id})
		}
	}
	return paired, nil
}

// colorOf is 0xRRGGBB of #RRGGBB; nil for none.
func colorOf(text string) *int {
	digits, ok := strings.CutPrefix(text, "#")
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(digits, 16, 32)
	if err != nil {
		return nil
	}
	v := int(n)
	return &v
}
