// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package ical reads and writes iCalendar (RFC 5545) as a tree of components and properties,
// cuts a published calendar into calendar objects, and reads and applies iTIP (RFC 5546). It
// also holds the content-line syntax vCard shares. Every input is hostile: sizes, nesting and
// counts are bounded, and nothing in a calendar is ever fetched. It knows nothing of the model:
// the sync maps between the two. It is the port of the iCalendar and iTIP parts of
// Sources/OutwrightDAV.
package ical
