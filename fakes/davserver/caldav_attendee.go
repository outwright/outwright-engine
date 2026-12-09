// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"net/url"
	"strings"
)

// What an attendee may change in an object the organiser controls (RFC 6638 › 3.2.2.1).

// RefuseAttendeeChanges: from now on an attendee's PUT that changes start, end, summary,
// location, status or sequence is refused with allowed-attendee-scheduling-object-change (403),
// as RFC 6638 › 3.2.2.1 lets a server do.
func (s *CalDAV) RefuseAttendeeChanges() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusesAttendeeChanges = true
}

// MakeReadOnly: from now on the calendar refuses writes (403), as one shared read-only after it
// was listed.
func (s *CalDAV) MakeReadOnly(calendar *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cal := s.calendars[key(calendar)]; cal != nil {
		cal.readOnly = true
	}
}

// isAttendees is whether the object is an attendee's: its ORGANIZER is someone else, and the
// account is among its ATTENDEEs.
func (s *CalDAV) isAttendees(ics string) bool {
	lines := unfolded(ics)
	organizer := ""
	for _, line := range lines {
		if strings.HasPrefix(strings.ToUpper(line), "ORGANIZER") {
			organizer = line
			break
		}
	}
	if organizer == "" || strings.HasSuffix(strings.ToLower(organizer), ":mailto:"+strings.ToLower(s.user)) {
		return false
	}
	for _, line := range lines {
		if isOwn(line, s.user) {
			return true
		}
	}
	return false
}

// organiserFields are the lines an attendee may not change, in order.
func organiserFields(ics string) []string {
	var out []string
	for _, line := range unfolded(ics) {
		upper := strings.ToUpper(line)
		for _, name := range []string{"DTSTART", "DTEND", "SUMMARY", "LOCATION", "STATUS", "SEQUENCE"} {
			if strings.HasPrefix(upper, name+":") || strings.HasPrefix(upper, name+";") {
				out = append(out, line)
				break
			}
		}
	}
	return out
}
