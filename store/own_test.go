// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// toAlias is an invitation from organiser to the account's extra address info@example.org.
func toAlias(response model.Response) model.EventDetails {
	return ev{title: "Planning", organizer: organiser, attendees: []model.Attendee{
		{Email: organiser, Response: model.ResponseAccepted}, {Email: "info@example.org", Response: response}}}.details()
}

func (f *inviteFixture) withAlias() {
	f.t.Helper()
	f.account.Addresses = []model.SenderAddress{{Email: "info@example.org"}}
	f.must(f.s.SaveAccount(ctx, f.account))
}

func TestAnInvitationToAnExtraAddressIsTheOwners(t *testing.T) {
	f := newInviteFixture(t, false)
	f.withAlias()
	f.remote(workHref+"a.ics", single("u1", toAlias(model.ResponseNeedsAction)), "")
	shown := f.theEvent()
	if !shown.IsInvitation || !shown.IsTentative || shown.IsEditable {
		t.Fatalf("shown %+v", shown)
	}
	f.must(f.s.Respond(ctx, shown.ID, model.ResponseAccepted, wholeEvent, true, ""))
	if s := f.theEvent(); s.OwnResponse == nil || *s.OwnResponse != model.ResponseAccepted || s.IsTentative {
		t.Fatalf("answered %+v", s)
	}
}

func TestAMeetingOrganizedFromAnExtraAddressIsEditable(t *testing.T) {
	f := newInviteFixture(t, false)
	f.withAlias()
	f.remote(workHref+"a.ics", single("u1", ev{organizer: "INFO@example.org", attendees: []model.Attendee{{Email: "bo@example.org"}}}.details()), "")
	if shown := f.theEvent(); !shown.IsEditable || shown.IsInvitation {
		t.Fatalf("shown %+v", shown)
	}
}

func TestHiddenRecomputed(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", toAlias(model.ResponseDeclined)), "")
	before, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	// Once the address is the account's, the invitation it declined there is hidden: the event
	// changes for the clients that follow the stamps.
	f.withAlias()
	after, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	if len(after) != 1 || len(before) != 1 {
		t.Fatalf("stamps %v %v", before, after)
	}
	for id := range after {
		if after[id] == before[id] {
			t.Fatal("the event did not change with the account's addresses")
		}
	}
	if len(f.all()) != 0 {
		t.Fatal("an invitation the owner declined at an extra address is shown")
	}
}
