// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightModelTests/EventOwnershipTests.swift and EventDetailsCodingTests.swift.

const me = "me@example.org"

func ownedEvent(organizer string, status EventStatus, attendees ...Attendee) EventDetails {
	d := calHour(calWall(2026, 11, 9, 9), "", "")
	d.Organizer = organizer
	d.Attendees = attendees
	d.Status = status
	return d
}

func TestOwnershipFollowsTheOrganizer(t *testing.T) {
	if !IsOrganizer(ownedEvent("", StatusConfirmed), []string{me}) || !IsOrganizer(ownedEvent("Me@Example.org", StatusConfirmed), []string{me}) {
		t.Error("the owner's own event is not the owner's")
	}
	if IsOrganizer(ownedEvent("boss@example.org", StatusConfirmed), []string{me}) {
		t.Error("the boss's event is the owner's")
	}
}

func TestTheOwnAttendeeIsFoundIgnoringCase(t *testing.T) {
	d := ownedEvent("boss@example.org", StatusConfirmed,
		Attendee{Email: "colleague@example.org", Response: ResponseAccepted}, Attendee{Email: "ME@EXAMPLE.ORG", Response: ResponseDeclined})
	if a, ok := OwnAttendee(d, []string{me}); !ok || a.Response != ResponseDeclined {
		t.Errorf("got %+v", a)
	}
	if _, ok := OwnAttendee(ownedEvent("", StatusConfirmed), []string{me}); ok {
		t.Error("an attendee where there is none")
	}
}

func TestTentativeFromStatusOrOwnResponse(t *testing.T) {
	if !IsTentative(ownedEvent("", StatusTentative), []string{me}) {
		t.Error("status")
	}
	if !IsTentative(ownedEvent("boss@example.org", StatusConfirmed, Attendee{Email: me, Response: ResponseTentative}), []string{me}) {
		t.Error("own answer")
	}
	theirs := ownedEvent("boss@example.org", StatusConfirmed,
		Attendee{Email: "other@example.org", Response: ResponseTentative}, Attendee{Email: me, Response: ResponseAccepted})
	if IsTentative(theirs, []string{me}) {
		t.Error("someone else's answer")
	}
}

func TestAnUnansweredInvitationDrawsTentative(t *testing.T) {
	if !IsTentative(ownedEvent("boss@example.org", StatusConfirmed, Attendee{Email: me, Response: ResponseNeedsAction}), []string{me}) {
		t.Error("unanswered")
	}
	if IsTentative(ownedEvent("boss@example.org", StatusConfirmed, Attendee{Email: me, Response: ResponseAccepted}), []string{me}) {
		t.Error("answered")
	}
}

func TestAnOwnEventWithoutAttendeesIsNotTentative(t *testing.T) {
	if IsTentative(ownedEvent("", StatusConfirmed), []string{me}) || IsTentative(ownedEvent(me, StatusConfirmed), []string{me}) {
		t.Error("own event")
	}
	// The organiser's own line awaiting an answer is not an invitation to the organiser.
	if IsTentative(ownedEvent(me, StatusConfirmed, Attendee{Email: me, Response: ResponseNeedsAction}), []string{me}) {
		t.Error("organiser's own line")
	}
}

func TestAnsweringSetsTheOwnLineOnly(t *testing.T) {
	d := ownedEvent("boss@example.org", StatusConfirmed,
		Attendee{Email: "ME@example.org", RSVP: true}, Attendee{Email: "other@example.org", RSVP: true})
	got := Answering(d, ResponseAccepted, []string{me})
	if got.Attendees[0].Response != ResponseAccepted || got.Attendees[0].RSVP || got.Attendees[1].Response != ResponseNeedsAction || !got.Attendees[1].RSVP {
		t.Errorf("got %+v", got.Attendees)
	}
	if d.Attendees[0].Response != ResponseNeedsAction {
		t.Error("the given details changed")
	}
	if !IsInvitation(d, []string{me}) || IsInvitation(ownedEvent(me, StatusConfirmed, Attendee{Email: me}), []string{me}) {
		t.Error("invitation")
	}
}

func TestDetailsRoundTrip(t *testing.T) {
	d := EventDetails{Title: "Dentist", Start: UTCTime(time.Unix(0, 0)), End: UTCTime(time.Unix(60, 0)), ShowAs: ShowAsAway, IsPrivate: true,
		Reminder: ptr(10), Attendees: []Attendee{{Email: "a@example.org", Name: "A", Response: ResponseDelegated, Role: "CHAIR", RSVP: true}},
		Organizer: "o@example.org", Status: StatusTentative, Sequence: 3}
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back EventDetails
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, d) {
		t.Fatalf("%v: %+v", err, back)
	}
	// Details saved without Show as and Private read as busy and not private.
	var plain EventDetails
	if err := json.Unmarshal([]byte(`{"title":"Lunch","start":{"kind":"utc","utc":0},"end":{"kind":"utc","utc":3600}}`), &plain); err != nil ||
		plain.ShowAs != ShowAsBusy || plain.IsPrivate || plain.Status != StatusConfirmed {
		t.Errorf("%v: %+v", err, plain)
	}
}

func TestAnAnswerWithACommentRoundTrips(t *testing.T) {
	for _, edit := range []EventEdit{
		{Kind: EditRespond, Response: ResponseAccepted, SendReply: true},
		{Kind: EditRespond, Response: ResponseDeclined, SendReply: true, Comment: "Away"},
		{Kind: EditUpdate, Details: ptr(calHour(calWall(2026, 1, 1, 9), "", "")), Rule: ptr(mustRule(t, "FREQ=DAILY")),
			Scope: EditScope{Occurrence: ptr(stockholmAt(calWall(2026, 1, 2, 9)))}},
	} {
		data, err := json.Marshal(edit)
		if err != nil {
			t.Fatal(err)
		}
		var back EventEdit
		if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, edit) {
			t.Errorf("%s: %v %+v", data, err, back)
		}
	}
}

func TestACommentIsOneTrimmedCappedLine(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		"   ":                   "",
		" Away\r\nback Monday ": "Away  back Monday",
		"a\x00b":                "ab",
	}
	for in, want := range cases {
		if got := EditComment(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := EditComment(strings.Repeat("å", MaxComment+5)); len([]rune(got)) != MaxComment {
		t.Errorf("long comment kept %d", len([]rune(got)))
	}
}

func TestFollowingTakesWhatTheSeriesChangedAndTheRangeHadAsItDid(t *testing.T) {
	old := calHour(calWall(2026, 1, 1, 9), "", "Standup")
	old.Place = "Room 1"
	next := old
	next.Title = "Daily"
	next.Place = "Room 2"
	rng := old
	rng.Place = "Room 9"
	got := rng.Following(old, next)
	if got.Title != "Daily" || got.Place != "Room 9" {
		t.Errorf("got %+v", got)
	}
}

func TestACalendarWithoutColourGetsTheSameOneEveryTime(t *testing.T) {
	a := PaletteColor("7c9e6679-7425-40de-944b-e07fc1f90ae7", "/cal/home/")
	if a != PaletteColor("7c9e6679-7425-40de-944b-e07fc1f90ae7", "/cal/home/") {
		t.Error("the colour changed")
	}
	found := false
	for _, c := range CalendarPalette {
		found = found || c == a
	}
	if !found {
		t.Errorf("%x is not in the palette", a)
	}
}
