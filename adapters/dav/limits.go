// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

// Every bound the package enforces on what a server sends (Sources/OutwrightDAV/DAVLimits.swift).
// Anything past a cap is refused or dropped, never trusted.
const (
	// MaxResponseBytes is the largest HTTP answer body read.
	MaxResponseBytes = 16 << 20
	// MaxDAVClasses is how many compliance classes of one DAV header are read.
	MaxDAVClasses = 64
	// MaxXMLDepth is the deepest element nesting in a multistatus.
	MaxXMLDepth = 32
	// MaxXMLTokens is how many XML tokens one multistatus may have.
	MaxXMLTokens = 4_000_000
	// MaxResponses is how many response elements one multistatus may have.
	MaxResponses = 50_000
	// MaxNameAttributes is how many name attributes are kept per property (a calendar's
	// components).
	MaxNameAttributes = 1_000
	// MaxRedirects is how many redirects one request follows.
	MaxRedirects = 5
	// MaxSyncRounds is how many truncated (507) rounds of one sync-collection are followed.
	MaxSyncRounds = 1_000
	// MaxVCardBytes is the largest vCard resource kept.
	MaxVCardBytes = 1 << 20
	// MaxICalendarBytes is the largest iCalendar resource kept.
	MaxICalendarBytes = 2 << 20
	// MaxCardsPerAddressBook is how many cards one address book may hold.
	MaxCardsPerAddressBook = 100_000
	// MaxAddressBooks is how many address books one account may have.
	MaxAddressBooks = 100
	// MaxResourcesPerCalendar is how many resources one calendar may hold.
	MaxResourcesPerCalendar = 100_000
	// MaxCalendars is how many calendars one account may have.
	MaxCalendars = 100
)

// Limits is the bounds a client holds what a server sends to; DefaultLimits is the constants
// above. A zero field is the constant's value, so a Client with no Limits holds the defaults.
type Limits struct {
	MaxResponseBytes  int
	MaxXMLDepth       int
	MaxXMLTokens      int
	MaxResponses      int
	MaxNameAttributes int
	MaxVCardBytes     int
	MaxICalendarBytes int
	// MultigetBatch is how many members one multiget asks for.
	MultigetBatch int
}

// DefaultLimits is the bounds a client holds with no Limits of its own.
func DefaultLimits() Limits {
	return Limits{MaxResponseBytes: MaxResponseBytes, MaxXMLDepth: MaxXMLDepth, MaxXMLTokens: MaxXMLTokens,
		MaxResponses: MaxResponses, MaxNameAttributes: MaxNameAttributes, MaxVCardBytes: MaxVCardBytes,
		MaxICalendarBytes: MaxICalendarBytes, MultigetBatch: multigetBatch}
}

// limits is the client's Limits, a zero field as its default.
func (c *Client) limits() Limits {
	l, d := c.Limits, DefaultLimits()
	for _, f := range []struct{ own, def *int }{{&l.MaxResponseBytes, &d.MaxResponseBytes}, {&l.MaxXMLDepth, &d.MaxXMLDepth},
		{&l.MaxXMLTokens, &d.MaxXMLTokens}, {&l.MaxResponses, &d.MaxResponses}, {&l.MaxNameAttributes, &d.MaxNameAttributes},
		{&l.MaxVCardBytes, &d.MaxVCardBytes}, {&l.MaxICalendarBytes, &d.MaxICalendarBytes}, {&l.MultigetBatch, &d.MultigetBatch}} {
		if *f.own <= 0 {
			*f.own = *f.def
		}
	}
	return l
}
