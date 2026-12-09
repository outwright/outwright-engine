// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import "testing"

// Google's CalDAV keeps a new event under its whole UID, escaped, whatever it was sent as: a new
// event is named so there from the start. Every other server gets the usual short name.
func TestANewEventIsNamedAsItsServerKeepsIt(t *testing.T) {
	for _, c := range []struct{ calDAV, uid, want string }{
		{"https://www.google.com/calendar/dav/me%40gmail.com/user/", "urn:uuid:3f2b-11", "urn%3Auuid%3A3f2b-11.ics"},
		{"https://www.google.com/calendar/dav/me%40gmail.com/user/", "a@example.org", "a%40example.org.ics"},
		{"https://dav.example.org/cal/", "urn:uuid:3f2b-11", "3f2b-11.ics"},
		{"", "a@example.org", "aexampleorg.ics"},
	} {
		if got := newEventName(c.calDAV, c.uid); got != c.want {
			t.Errorf("%s, %s: %q", c.calDAV, c.uid, got)
		}
	}
}
