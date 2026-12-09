// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"fmt"
	"time"
)

// OccurrenceToken names an occurrence of a series on the wire, made from its RECURRENCE-ID and
// nothing else: a day (20261120), a floating time (20261120T090000), or the instant a time in a
// zone or in UTC names (20261120T080000Z), its zone read through zones (the object's
// VTIMEZONEs) and local. A zone's name is the calendar object's text (a TZID may say anything),
// so it is never in the token. "" for a time that names no instant.
func OccurrenceToken(t EventTime, local *time.Location, zones map[string]ZoneRules) string {
	c := t.Wall
	switch t.Kind {
	case TimeDate:
		return fmt.Sprintf("%04d%02d%02d", c.Year, c.Month, c.Day)
	case TimeFloating:
		return fmt.Sprintf("%04d%02d%02dT%02d%02d%02d", c.Year, c.Month, c.Day, c.Hour, c.Minute, c.Second)
	case TimeUTC:
		return time.Unix(t.UTC, 0).UTC().Format(OccurrenceInstantLayout)
	}
	at, ok := t.Instant(local, zones)
	if !ok {
		return ""
	}
	return at.UTC().Format(OccurrenceInstantLayout)
}

// OccurrenceInstantLayout is the layout of an occurrence token that names an instant.
const OccurrenceInstantLayout = "20060102T150405Z"
