// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"strings"
	"testing"
)

func readICS(t *testing.T, lines ...string) Component {
	t.Helper()
	c, err := Read([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestApplyingMarksAnExtraAddressAsToBeAnswered(t *testing.T) {
	cal := readICS(t, "BEGIN:VEVENT", "UID:u1", "DTSTAMP:20261123T100000Z", "DTSTART:20261201T100000Z",
		"ORGANIZER:mailto:bo@example.org", "ATTENDEE:mailto:info@example.org", "END:VEVENT")
	got := Applying(ITIPMessage{Method: MethodRequest, Calendar: cal}, nil, Own{"anna@example.org", "info@example.org"})
	if a := ownAnswer(events(got)[0], Own{"info@example.org"}); a != "NEEDS-ACTION" {
		t.Fatalf("own answer %q", a)
	}
}

func TestAMeetingFromAnExtraAddressMailsTheOthers(t *testing.T) {
	cal := readICS(t, "BEGIN:VEVENT", "UID:u2", "DTSTAMP:20261123T100000Z", "DTSTART:20261201T100000Z",
		"ORGANIZER:mailto:info@example.org", "ATTENDEE:mailto:anna@example.org", "ATTENDEE:mailto:bo@example.org", "END:VEVENT")
	if mailed := MailedAttendees(cal, Own{"anna@example.org", "info@example.org"}, false); len(mailed) != 1 || mailed[0] != "bo@example.org" {
		t.Fatalf("mailed %v", mailed)
	}
}
