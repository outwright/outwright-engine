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
