// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "testing"

func TestAnInvitationToAnExtraAddressIsTheOwners(t *testing.T) {
	own := []string{"anna@example.org", "info@example.org"}
	d := EventDetails{Organizer: "bo@example.org", Attendees: []Attendee{
		{Email: "carl@example.org"}, {Email: "INFO@example.org", Response: ResponseNeedsAction, RSVP: true}}}
	if !IsInvitation(d, own) || IsOrganizer(d, own) || !IsTentative(d, own) {
		t.Fatal("an invitation to an extra address is not the owner's")
	}
	answered := Answering(d, ResponseAccepted, own)
	if a, ok := OwnAttendee(answered, own); !ok || a.Response != ResponseAccepted || a.RSVP {
		t.Fatalf("answered %+v", a)
	}
	mine := EventDetails{Organizer: "info@example.org"}
	if !IsOrganizer(mine, own) {
		t.Fatal("a meeting organized from an extra address is not the owner's")
	}
}

func TestInvitedTwiceIsOneOwnAttendee(t *testing.T) {
	own := []string{"anna@example.org", "info@example.org"}
	d := EventDetails{Organizer: "bo@example.org", Attendees: []Attendee{{Email: "info@example.org"}, {Email: "anna@example.org"}}}
	if a, ok := OwnAttendee(d, own); !ok || a.Email != "anna@example.org" {
		t.Fatalf("own %+v", a)
	}
}
