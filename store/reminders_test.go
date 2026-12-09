// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// What the daemon handed the system's notifications outlives it: a daemon started again withdraws
// a reminder an earlier one handed over, when its event is gone.
func TestTheHandedRemindersSurviveAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	empty, err := s.HandedReminders(ctx)
	if err != nil || len(empty) != 0 {
		t.Fatalf("before any: %v %v", empty, err)
	}
	handed := map[string]HandedReminder{
		"outwright.event.1.100": {Fire: 40, Title: "Lunch", Body: "12:00–13:00"},
		"outwright.event.2.200": {Fire: 140, Title: "Review", Body: "14:00–15:00"},
	}
	if err := s.SetHandedReminders(ctx, handed); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	again := open(t, path)
	got, err := again.HandedReminders(ctx)
	if err != nil || !maps.Equal(got, handed) {
		t.Fatalf("got %v %v", got, err)
	}
	if err := again.SetHandedReminders(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := again.HandedReminders(ctx); len(got) != 0 {
		t.Fatalf("after clearing: %v", got)
	}
}

// A stamp changes when anything a client shows of the event or contact changes, and only then; a
// removed one has none. A subscribed calendar's events are its own: account "".
func TestEventStampsTellWhatChanged(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("a", meeting("Planning")), "e1")
	f.remote("/cal/work/b.ics", single("b", meeting("Review")), "e1")
	sub, err := f.s.AddSubscription(ctx, "k1", "example.org", "Feed", nil)
	f.must(err)
	f.remoteIn(sub, "uid:c", single("c", meeting("Published")), "e1", calWindow)
	before, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	if len(before) != 2 {
		t.Fatalf("stamps %v", before)
	}
	// The same lengths: a stamp tells content, not sizes.
	f.remote("/cal/work/a.ics", single("a", meeting("Planxing")), "e2")
	f.must(f.s.RemoveRemoteEvents(ctx, f.cal.ID, []string{"/cal/work/b.ics"}))
	after, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	a := f.titled("Planxing").ID
	if len(after) != 1 || after[a] == before[a] || after[a] == "" {
		t.Fatalf("before %v after %v", before, after)
	}
	subscribed, err := f.s.EventStamps(ctx, "")
	f.must(err)
	if len(subscribed) != 1 {
		t.Fatalf("subscribed %v", subscribed)
	}
	// An owner's change queued is a change too.
	f.must(f.s.UpdateEvent(ctx, a, meeting("Planning again"), nil, wholeEvent))
	queued, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	if queued[a] == after[a] {
		t.Error("a queued change kept the stamp")
	}
	same, err := f.s.EventStamps(ctx, f.account.ID)
	f.must(err)
	if !maps.Equal(same, queued) {
		t.Error("the stamps changed with nothing changed")
	}
}

func TestContactStampsTellWhatChanged(t *testing.T) {
	f := newFixture(t)
	f.account.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Work"}}))
	books, err := f.s.AddressBooks(ctx, f.account.ID)
	f.must(err)
	if len(books) != 1 {
		t.Fatalf("books %v", books)
	}
	bo, err := f.s.CreateContact(ctx, model.ContactDetails{GivenName: "Bo"}, nil, books[0].ID)
	f.must(err)
	ann, err := f.s.CreateContact(ctx, model.ContactDetails{GivenName: "Ann"}, nil, books[0].ID)
	f.must(err)
	before, err := f.s.ContactStamps(ctx, f.account.ID)
	f.must(err)
	if len(before) != 2 {
		t.Fatalf("stamps %v", before)
	}
	f.must(f.s.UpdateContact(ctx, bo, model.ContactDetails{GivenName: "Bo", FamilyName: "Berg"}))
	after, err := f.s.ContactStamps(ctx, f.account.ID)
	f.must(err)
	if after[bo] == before[bo] || after[ann] != before[ann] {
		t.Fatalf("before %v after %v", before, after)
	}
	if other, _ := f.s.ContactStamps(ctx, "nobody"); len(other) != 0 {
		t.Errorf("another account's %v", other)
	}
}
