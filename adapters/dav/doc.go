// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package dav speaks WebDAV, CalDAV (RFC 4791), CardDAV (RFC 6352) and published calendar feeds
// over HTTPS, as Sources/OutwrightDAV does for the app: redirects followed by hand, credentials
// only to the hosts given, answers bounded in size and time, XML read with caps on size, depth and
// tokens and no entities. It knows no calendar or contact model; the sync services map between
// them.
package dav
