// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"net/url"
	"strings"

	"github.com/outwright/outwright-engine/store"
)

// googleCalDAVHost is Google's CalDAV, which keeps a new event under its whole UID, escaped,
// whatever name it was sent to, and says nothing of it (seen 2026-11-25).
const googleCalDAVHost = "www.google.com"

// maxEventName is the longest escaped UID used as a name; a longer one gets the usual name.
const maxEventName = 1024

// newEventName is the name a new event is sent to in a calendar of the account's CalDAV address:
// on Google's, its UID escaped as Google keeps it; elsewhere the store's short name for it.
func newEventName(calDAV, uid string) string {
	if u, err := url.Parse(calDAV); err == nil && strings.EqualFold(u.Hostname(), googleCalDAVHost) {
		if escaped := escapeAll(uid); escaped != "" && len(escaped) <= maxEventName {
			return escaped + ".ics"
		}
	}
	return store.ResourceName(uid) + ".ics"
}

// escapeAll is s with every byte but letters, digits and "-", "_", ".", "~" percent-escaped.
func escapeAll(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}
