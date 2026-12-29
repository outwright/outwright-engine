// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
	"time"
)

// standing is the account's queue standing of area; false for none.
func (f *fixture) standing(area string) (QueueStanding, bool) {
	f.t.Helper()
	all, err := f.s.QueueStandings(ctx)
	f.must(err)
	for _, q := range all {
		if q.Account == f.account.ID && q.Area == area {
			return q, true
		}
	}
	return QueueStanding{}, false
}

// queuedBetween fails the test unless at lies between before and after, at the millisecond the
// store keeps.
func queuedBetween(t *testing.T, at, before, after time.Time) {
	t.Helper()
	if at.Before(before.Truncate(time.Millisecond)) || at.After(after) {
		t.Fatalf("queued at %v, not between %v and %v", at, before, after)
	}
}

// An owner's event change keeps since when it waits, through further edits, and the code of the
// last try the server could not take: the report's calendar line has them.
func TestAQueuedEventChangeStandsWithSinceWhenAndItsLastCode(t *testing.T) {
	f := newCalFixture(t, false)
	before := time.Now()
	id, err := f.s.CreateEvent(ctx, meeting("Planning"), nil, f.cal.ID)
	f.must(err)
	after := time.Now()
	queued := f.firstPending().QueuedAt
	queuedBetween(t, queued, before, after)
	f.must(f.s.UpdateEvent(ctx, id, meeting("Planning again"), nil, wholeEvent))
	sent := f.firstPending()
	if !sent.QueuedAt.Equal(queued) {
		t.Fatalf("an edit moved the wait's start from %v to %v", queued, sent.QueuedAt)
	}
	for i, code := range []string{"dav.status.500", "dav.status.502"} {
		_, err := f.s.EventChangeAttempted(ctx, id, sent.Revision, code, time.Unix(int64(i)*3600, 0), time.Hour)
		f.must(err)
	}
	q, ok := f.standing("calendar")
	if !ok || q.Count != 1 || !q.Oldest.Equal(queued) || q.Attempts != 2 || q.Code != "dav.status.502" {
		t.Fatalf("standing %+v (%v), want 1 since %v, 2 tries, dav.status.502", q, ok, queued)
	}
}

// An owner's contact change keeps since when it waits and the code of the last try.
func TestAQueuedContactChangeStandsWithSinceWhenAndItsLastCode(t *testing.T) {
	f := newContactFixture(t)
	before := time.Now()
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	after := time.Now()
	queued := f.firstPending().QueuedAt
	queuedBetween(t, queued, before, after)
	f.must(f.s.UpdateContact(ctx, id, person("Ny", "Persson")))
	sent := f.firstPending()
	if !sent.QueuedAt.Equal(queued) {
		t.Fatalf("an edit moved the wait's start from %v to %v", queued, sent.QueuedAt)
	}
	_, err = f.s.ContactChangeAttempted(ctx, id, sent.Revision, "dav.status.500", time.Unix(0, 0), time.Hour)
	f.must(err)
	q, ok := f.standing("contacts")
	if !ok || q.Count != 1 || !q.Oldest.Equal(queued) || q.Attempts != 1 || q.Code != "dav.status.500" {
		t.Fatalf("standing %+v (%v), want 1 since %v, 1 try, dav.status.500", q, ok, queued)
	}
}

// A change queued again after the last one was sent waits from its own queuing, its code not the
// one before it.
func TestAContactChangeQueuedAgainWaitsFromThen(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	first := f.firstPending()
	_, err = f.s.ContactChangeAttempted(ctx, id, first.Revision, "dav.status.500", time.Unix(0, 0), time.Hour)
	f.must(err)
	f.must(f.s.ContactChangeDone(ctx, id, ContactDone{Href: "/book/ny.vcf", ETag: "e1", VCard: []byte("BEGIN:VCARD"), Revision: first.Revision}))
	if _, ok := f.standing("contacts"); ok {
		t.Fatal("a sent change still stands")
	}
	before := time.Now()
	f.must(f.s.UpdateContact(ctx, id, person("Ny", "Persson")))
	queuedBetween(t, f.firstPending().QueuedAt, before, time.Now())
	if q, _ := f.standing("contacts"); q.Code != "" || q.Attempts != 0 {
		t.Fatalf("standing %+v carries the sent change's try", q)
	}
}

// Event and contact changes queued before their start was kept are listed with no start, never
// one made up, and keep no code.
func TestChangesQueuedBeforeTheirStartWasKeptStandWithoutOne(t *testing.T) {
	all := migrations
	migrations = all[:len(all)-1]
	t.Cleanup(func() { migrations = all })
	f := newCalFixture(t, false)
	f.account.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Contacts"}}))
	books, err := f.s.AddressBooks(ctx, f.account.ID)
	f.must(err)
	_, err = f.s.CreateEvent(ctx, meeting("Planning"), nil, f.cal.ID)
	f.must(err)
	_, err = f.s.CreateContact(ctx, person("Ny", "Person"), nil, books[0].ID)
	f.must(err)
	_ = f.s.Close()
	migrations = all
	f.s = open(t, f.path)
	for _, area := range []string{"calendar", "contacts"} {
		if q, ok := f.standing(area); !ok || q.Count != 1 || !q.Oldest.IsZero() || q.Code != "" {
			t.Errorf("%s standing %+v (%v)", area, q, ok)
		}
	}
	if p := f.firstPending(); !p.QueuedAt.IsZero() {
		t.Errorf("queued at %v", p.QueuedAt)
	}
}
