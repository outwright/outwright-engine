// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import "errors"

// The bounds on iCalendar from a server (DAVLimits.swift). Anything past a cap is refused or
// dropped, never trusted.
const (
	// MaxBytes is one iCalendar resource.
	MaxBytes = 2 << 20
	// MaxLineBytes is one unfolded content line: the resource cap bounds it.
	MaxLineBytes = MaxBytes
	// MaxLineParameters is the parameter values on one content line, a parameter without a value
	// counting as one; a line with more is malformed and left out. Swift's reader has no such cap:
	// it bounds what a line of empty values (X;A=,,,,…) costs to keep.
	MaxLineParameters = 1_000
	// EntryBytes is the input each property and parameter value read must be paid for with, on
	// average: a read keeps at most len/EntryBytes + EntrySlack of them, else the calendar is
	// past a limit. A property costs the reader some 100 bytes and a parameter value 40, so
	// without it a feed of the shortest lines (X:v, X;A;A;…:v) would keep twenty times its size.
	// Real calendars spend 25 bytes or more on each (an event's BEGIN, UID, DTSTAMP and END
	// alone). Swift's reader has no such bound.
	EntryBytes = 16
	// EntrySlack is the entries a read may keep beyond len/EntryBytes.
	EntrySlack = 1_024
	// MaxComponents is the components in one resource, nested ones included.
	MaxComponents = 1_000
	// MaxDepth is the nesting of components, the VCALENDAR counting as the first level.
	MaxDepth = 8
	// MaxProperties is the properties in one component.
	MaxProperties = 2_000
	// MaxAlarms is the VALARMs in one event.
	MaxAlarms = 10
	// MaxFeedBytes is one published calendar file (a subscription): one HTTP answer.
	MaxFeedBytes = 16 << 20
	// MaxFeedComponents is the components in one published calendar file, nested ones included.
	MaxFeedComponents = 100_000
	// MaxFeedObjects is the calendar objects (events by UID) in one published calendar file.
	MaxFeedObjects = 20_000
	// MaxFeedZoneBytes is one VTIMEZONE of a published calendar, written; a larger one is left
	// out (each object carries a copy of the zones it names).
	MaxFeedZoneBytes = 64 << 10
	// MaxFeedOutputBytes is everything one published calendar's objects add up to, written.
	MaxFeedOutputBytes = 32 << 20
)

// Why a calendar could not be read. No error carries calendar text.
var (
	ErrMalformed = errors.New("ical: the calendar is malformed")
	ErrTooLarge  = errors.New("ical: the calendar is past a limit")
)

// Limits is the bounds a read holds a calendar to; DefaultLimits is the constants above. A zero
// field is the constant's value, so a Limits with one field set holds the rest to the defaults. A
// test sets them small to cross each with a few items.
type Limits struct {
	MaxBytes           int
	MaxLineParameters  int
	MaxComponents      int
	MaxDepth           int
	MaxProperties      int
	MaxAlarms          int
	MaxFeedBytes       int
	MaxFeedComponents  int
	MaxFeedObjects     int
	MaxFeedZoneBytes   int
	MaxFeedOutputBytes int
}

// DefaultLimits is the bounds Read, ReadPublished and ReadFeed hold to.
func DefaultLimits() Limits {
	return Limits{MaxBytes: MaxBytes, MaxLineParameters: MaxLineParameters, MaxComponents: MaxComponents,
		MaxDepth: MaxDepth, MaxProperties: MaxProperties, MaxAlarms: MaxAlarms, MaxFeedBytes: MaxFeedBytes,
		MaxFeedComponents: MaxFeedComponents, MaxFeedObjects: MaxFeedObjects, MaxFeedZoneBytes: MaxFeedZoneBytes,
		MaxFeedOutputBytes: MaxFeedOutputBytes}
}

// orDefaults is the limits with each zero or negative field as its default.
func (l Limits) orDefaults() Limits {
	d := DefaultLimits()
	for _, f := range []struct{ own, def *int }{{&l.MaxBytes, &d.MaxBytes}, {&l.MaxLineParameters, &d.MaxLineParameters},
		{&l.MaxComponents, &d.MaxComponents}, {&l.MaxDepth, &d.MaxDepth}, {&l.MaxProperties, &d.MaxProperties},
		{&l.MaxAlarms, &d.MaxAlarms}, {&l.MaxFeedBytes, &d.MaxFeedBytes}, {&l.MaxFeedComponents, &d.MaxFeedComponents},
		{&l.MaxFeedObjects, &d.MaxFeedObjects}, {&l.MaxFeedZoneBytes, &d.MaxFeedZoneBytes},
		{&l.MaxFeedOutputBytes, &d.MaxFeedOutputBytes}} {
		if *f.own <= 0 {
			*f.own = *f.def
		}
	}
	return l
}
