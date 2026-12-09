// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/contacts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// What the calendar and contact commands ask of the service, against the fake servers: each
// answer the store gives, and each of its failures as one of the service's errors.

// The calendars: one by id, the default (the owner's choice, else the first writable calendar of
// an account), and a subscribed one never made the default.
func TestTheDefaultCalendarIsTheOwnersChoiceElseTheFirstWritable(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.AddCalendar("Home", davserver.Calendar{})
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	work, home := h.calendarNamed("Work"), h.calendarNamed("Home")
	if _, err := s.Calendar(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown calendar: %v", err)
	}
	first, err := s.DefaultCalendar(h.ctx)
	h.must(err)
	if first.AccountID != h.account.ID || first.IsReadOnly {
		t.Fatalf("the default with none chosen: %+v", first)
	}
	chosen := home
	if first.ID == home {
		chosen = work
	}
	h.must(s.SetDefaultCalendar(h.ctx, chosen))
	got, err := s.DefaultCalendar(h.ctx)
	h.must(err)
	if got.ID != chosen {
		t.Errorf("the default is %v, want the chosen %v", got.ID, chosen)
	}
	if err := s.SetDefaultCalendar(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown calendar made the default: %v", err)
	}
	sub, err := h.store.AddSubscription(h.ctx, "k1", "example.org", "Feed", nil)
	h.must(err)
	if err := s.SetDefaultCalendar(h.ctx, sub); !errors.Is(err, ErrNotEditable) {
		t.Errorf("a subscribed calendar made the default: %v", err)
	}
}

// With no writable calendar of any account, there is no default.
func TestNoWritableCalendarIsNoDefault(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Shared", davserver.Calendar{ReadOnly: true})
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	if _, err := s.DefaultCalendar(h.ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("a default among read-only calendars: %v", err)
	}
}

// The events as the calendar shows them: the occurrences in a window, one event and its series,
// a search, and the store's "no such event" as ErrNotFound.
func TestEventsAreReadAsTheCalendarShowsThem(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, "FREQ=DAILY;COUNT=3"), "a", work)
	h.caldav.PutEvent(eventText("b", "Review", 48, ""), "b", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	all, err := s.Occurrences(h.ctx, fixedNow, fixedNow.AddDate(0, 0, 7), nil)
	h.must(err)
	if len(all) != 4 {
		t.Fatalf("%d occurrences, want 3 of the series and the review", len(all))
	}
	none, err := s.Occurrences(h.ctx, fixedNow, fixedNow.AddDate(0, 0, 7), []model.CalendarID{9999})
	h.must(err)
	if len(none) != 0 {
		t.Errorf("an unknown calendar has %d occurrences", len(none))
	}
	var planning model.EventID
	for _, e := range all {
		if e.Occurrence.Details.Title == "Planning" {
			planning = e.ID
		}
	}
	series, err := s.Series(h.ctx, planning)
	h.must(err)
	if series.Base.Title != "Planning" || series.Rule == nil || series.Rule.Freq != model.Daily {
		t.Errorf("series %+v", series)
	}
	if _, err := s.Series(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown series: %v", err)
	}
	if _, err := s.Event(h.ctx, 9999, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown event: %v", err)
	}
	found, err := s.SearchEvents(h.ctx, "review", 10)
	h.must(err)
	if len(found) != 1 || found[0].Occurrence.Details.Title != "Review" {
		t.Errorf("found %v", found)
	}
	n, err := s.RefusedEventCount(h.ctx, h.calendarNamed("Work"))
	h.must(err)
	if n != 0 {
		t.Errorf("%d refused", n)
	}
	if !s.Now().Equal(fixedNow) || s.Zone() != stockholm {
		t.Errorf("the clock %v in %v", s.Now(), s.Zone())
	}
}

// What only an invitation takes: an own reminder and a decline by deleting are refused on an
// event the owner organises; removing a cancelled meeting is refused on one not cancelled; a
// reply retried where none failed does nothing; a message read as no invitation is none.
func TestInvitationOnlyActionsAreRefusedOnTheOwnersEvent(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	id := h.all()[0].ID
	ten := 10
	if err := s.SetOwnReminder(h.ctx, id, &ten, model.EditScope{}); !errors.Is(err, ErrNotEditable) {
		t.Errorf("an own reminder on the owner's event: %v", err)
	}
	if err := s.RemoveCancelled(h.ctx, id); !errors.Is(err, ErrNotEditable) {
		t.Errorf("removed as cancelled: %v", err)
	}
	if err := s.RemoveCancelled(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown event removed as cancelled: %v", err)
	}
	h.must(s.RetryReply(h.ctx, id))
	if _, ok, err := s.Invitation(h.ctx, 9999); err != nil || ok {
		t.Errorf("an unknown message is an invitation: %v, %v", ok, err)
	}
	if len(h.all()) != 1 {
		t.Error("a refused action changed the calendar")
	}
}

// An invitation: the owner's own reminder is kept on it, and declining by deleting takes it out
// of the calendar with the answer queued.
func TestAnInvitationTakesAnOwnReminderAndADeclineByDeleting(t *testing.T) {
	h := newHarness(t)
	h.caldav.StopAutoScheduling()
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("inv", "Planning", 24, "", "ORGANIZER:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+h.account.Email), "inv", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	id := h.all()[0].ID
	ten := 10
	h.must(s.SetOwnReminder(h.ctx, id, &ten, model.EditScope{}))
	h.must(s.DeclineByDeleting(h.ctx, id, model.EditScope{}))
	if n := len(h.all()); n != 0 {
		t.Errorf("%d shown after declining by deleting", n)
	}
	pending, err := h.store.PendingEventChanges(h.ctx, h.account.ID)
	h.must(err)
	declined := false
	for _, p := range pending {
		for _, e := range p.Edits {
			if e.Kind == model.EditRespond && e.Response == model.ResponseDeclined {
				declined = true
			}
		}
	}
	if !declined {
		t.Errorf("no decline queued: %+v", pending)
	}
}

// The account's own facts: its address, every address it sends from, and the protocols its
// calendars and contacts come over; an unknown account is ErrNotFound for each.
func TestTheAccountsAddressesAndProtocols(t *testing.T) {
	h := newHarness(t)
	h.account.Addresses = []model.SenderAddress{{Email: "Alias@Example.org", Name: "Alias"}}
	h.account.ContactsVia = model.ContactsViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	s := h.service()
	address, err := s.AccountAddress(h.ctx, h.account.ID)
	h.must(err)
	if address != h.account.Email {
		t.Errorf("address %q", address)
	}
	all, err := s.AccountAddresses(h.ctx, h.account.ID)
	h.must(err)
	if len(all) != 2 || all[0] != strings.ToLower(h.account.Email) || all[1] != "alias@example.org" {
		t.Errorf("addresses %v", all)
	}
	if via, err := s.ContactsVia(h.ctx, h.account.ID); err != nil || via != model.ContactsViaGraph {
		t.Errorf("contacts via %q, %v", via, err)
	}
	if via, err := s.CalendarVia(h.ctx, h.account.ID); err != nil || via == model.CalendarViaGraph {
		t.Errorf("calendar via %q, %v", via, err)
	}
	unknown := model.NewAccountID()
	if _, err := s.AccountAddress(h.ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("address of an unknown account: %v", err)
	}
	if _, err := s.AccountAddresses(h.ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("addresses of an unknown account: %v", err)
	}
	if _, err := s.ContactsVia(h.ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("contacts of an unknown account: %v", err)
	}
	if _, err := s.CalendarVia(h.ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("calendar of an unknown account: %v", err)
	}
}

// Any rule fits a DAV or subscribed calendar; a Graph account's calendar only what Graph's
// patterns hold.
func TestACalendarHoldsTheRulesItsProtocolCan(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	work := h.calendarNamed("Work")
	sub, err := h.store.AddSubscription(h.ctx, "k1", "example.org", "Feed", nil)
	h.must(err)
	start := model.UTCTime(fixedNow)
	hourly := model.RecurrenceRule{Freq: model.Hourly, Interval: 1}
	daily := model.RecurrenceRule{Freq: model.Daily, Interval: 1}
	for _, cal := range []model.CalendarID{work, sub} {
		if ok, err := s.CanHold(h.ctx, cal, hourly, start); err != nil || !ok {
			t.Errorf("calendar %v: %v, %v", cal, ok, err)
		}
	}
	if _, err := s.CanHold(h.ctx, 9999, daily, start); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown calendar: %v", err)
	}
	h.account.CalendarVia = model.CalendarViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	if ok, err := s.CanHold(h.ctx, work, hourly, start); err != nil || ok {
		t.Errorf("an hourly rule over Graph: %v, %v", ok, err)
	}
	if ok, err := s.CanHold(h.ctx, work, daily, start); err != nil || !ok {
		t.Errorf("a daily rule over Graph: %v, %v", ok, err)
	}
}

// pngPhoto is a small synthetic photo the contacts keep.
func pngPhoto(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The contacts as the app reads them: listed by book and text, searched, found by address, one
// by id with its photo; a deleted contact is no longer found.
func TestContactsAreReadAsTheAppShowsThem(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Friends", false)
	h.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL:bo@example.org"), "b", book)
	h.carddav.PutCard(card("a", "Ann", "Ek", "EMAIL:ann@example.org"), "a", book)
	h.carddav.PutCard(card("c", "Cid", "Ahl"), "c", book)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	if len(books) != 1 {
		t.Fatalf("books %v", books)
	}
	listed, err := listContacts(h.ctx, s, []model.AddressBookID{books[0].ID}, "")
	h.must(err)
	if len(listed) != 3 || listed[0].Details.FamilyName != "Ahl" {
		t.Fatalf("listed %v, want three by family name", listed)
	}
	if got, err := listContacts(h.ctx, s, nil, "berg"); err != nil || len(got) != 1 {
		t.Errorf("listed by text %v, %v", got, err)
	}
	if got, err := s.SearchContacts(h.ctx, "", nil, 0, 2); err != nil || len(got) != 2 {
		t.Errorf("every contact up to two: %v, %v", got, err)
	}
	if got, err := s.SearchContacts(h.ctx, "", nil, 0, -1); err != nil || len(got) != 0 {
		t.Errorf("a negative limit: %v, %v", got, err)
	}
	if got, err := s.SearchContacts(h.ctx, "ann", nil, 0, 10); err != nil || len(got) != 1 {
		t.Errorf("searched %v, %v", got, err)
	}
	with, err := s.ContactsWithEmail(h.ctx, "BO@example.org")
	h.must(err)
	if len(with) != 1 || with[0].Details.GivenName != "Bo" {
		t.Fatalf("with the address %v", with)
	}
	bo := with[0].ID
	if got, err := s.Contact(h.ctx, bo); err != nil || got.ID != bo {
		t.Errorf("one contact %v, %v", got.ID, err)
	}
	if photo, err := s.ContactPhoto(h.ctx, bo, true); err != nil || photo != nil {
		t.Errorf("a contact without a photo has %d bytes, %v", len(photo), err)
	}
	h.must(s.DeleteContact(h.ctx, bo))
	if _, err := s.Contact(h.ctx, bo); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted contact is found: %v", err)
	}
	if _, err := s.ContactPhoto(h.ctx, bo, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted contact's photo: %v", err)
	}
	if _, err := s.Contact(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown contact: %v", err)
	}
}

// The editor's save with a photo: the photo made with the contact is read back, replaced with
// none it goes, and both reach the server's queue. A contact in a read-only book is not the
// owner's to make.
func TestAContactsPhotoIsKeptAndReplaced(t *testing.T) {
	h := newHarness(t)
	h.carddav.AddBook("Friends", false)
	h.carddav.AddBook("Directory", true)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	var friends, directory model.AddressBookID
	for _, b := range books {
		if b.Name == "Friends" {
			friends = b.ID
		} else {
			directory = b.ID
		}
	}
	photo := pngPhoto(t)
	id, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Bo"}, photo, friends)
	h.must(err)
	got, err := s.ContactPhoto(h.ctx, id, false)
	h.must(err)
	if !bytes.Equal(got, photo) {
		t.Errorf("the photo read back is %d bytes, want %d", len(got), len(photo))
	}
	h.must(s.UpdateContactAndPhoto(h.ctx, id, model.ContactDetails{GivenName: "Bo", FamilyName: "Berg"}, nil))
	got, err = s.ContactPhoto(h.ctx, id, false)
	h.must(err)
	if got != nil {
		t.Errorf("the photo stays after it was taken away: %d bytes", len(got))
	}
	c, err := s.Contact(h.ctx, id)
	h.must(err)
	if c.Details.FamilyName != "Berg" {
		t.Errorf("the edit is lost: %+v", c.Details)
	}
	if _, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Ann"}, nil, directory); !errors.Is(err, ErrNotEditable) {
		t.Errorf("made in a read-only book: %v", err)
	}
	if _, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Ann"}, nil, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("made in an unknown book: %v", err)
	}
	if err := s.UpdateContactAndPhoto(h.ctx, 9999, model.ContactDetails{}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown contact edited: %v", err)
	}
	if err := s.RetryFailedContactPhoto(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("retried an unknown contact: %v", err)
	}
	if err := s.DiscardFailedContactChange(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("discarded an unknown contact's change: %v", err)
	}
}

// A contact with no failed change is left alone by a retry and a discard, as an event is: a
// contact made here and not yet sent stays, with its change still queued.
func TestADiscardWithNoFailedChangeKeepsTheContact(t *testing.T) {
	h := newHarness(t)
	h.carddav.AddBook("Friends", false)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	id, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo", FamilyName: "Berg"}, books[0].ID)
	h.must(err)
	h.must(s.RetryFailedContactPhoto(h.ctx, id))
	h.must(s.DiscardFailedContactChange(h.ctx, id))
	if c, err := s.Contact(h.ctx, id); err != nil || c.Details.FamilyName != "Berg" {
		t.Errorf("after a retry and a discard of nothing: %+v, %v", c.Details, err)
	}
	if n, err := s.UnsentChanges(h.ctx, h.account.ID, false); err != nil || n != 1 {
		t.Errorf("%d unsent, %v: the create is no longer queued", n, err)
	}
}

// A change the server refused is given up: the server's version comes back.
func TestAFailedContactChangeIsGivenUpForTheServersVersion(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Friends", false)
	h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	all, err := listContacts(h.ctx, s, nil, "")
	h.must(err)
	id := all[0].ID
	h.carddav.FailWrites(403, 100)
	edited := all[0].Details
	edited.FamilyName = "Mine"
	h.must(s.UpdateContact(h.ctx, id, edited))
	c.RefreshAll(h.ctx)
	held, err := s.Contact(h.ctx, id)
	h.must(err)
	if !held.ChangeFailed {
		t.Fatalf("the refused change is not marked failed: %+v", held)
	}
	h.must(s.DiscardFailedContactChange(h.ctx, id))
	back, err := s.Contact(h.ctx, id)
	h.must(err)
	if back.ChangeFailed || back.Details.FamilyName != "Berg" {
		t.Errorf("after the discard: failed %v, %q", back.ChangeFailed, back.Details.FamilyName)
	}
}

// A failed event change given up brings the server's version back; an event with none is left.
func TestAFailedEventChangeIsGivenUpForTheServersVersion(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	id := h.all()[0].ID
	h.must(s.DiscardFailedChange(h.ctx, id))
	if got := h.all()[0].Occurrence.Details.Title; got != "Planning" {
		t.Fatalf("a discard of nothing changed the event: %q", got)
	}
	if err := s.DiscardFailedChange(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown event: %v", err)
	}
	h.caldav.MakeReadOnly(work)
	d := h.all()[0].Occurrence.Details
	d.Title = "Mine"
	h.must(s.UpdateEvent(h.ctx, id, d, nil, model.EditScope{}))
	c.RefreshAll(h.ctx)
	if !h.all()[0].ChangeFailed {
		t.Fatalf("the refused change is not marked failed: %+v", h.all()[0])
	}
	h.must(s.DiscardFailedChange(h.ctx, id))
	if got := h.all(); len(got) != 1 || got[0].ChangeFailed || got[0].Occurrence.Details.Title != "Planning" {
		t.Errorf("after the discard: %+v", got)
	}
}

// An event's conflict: the owner's change met the server's newer version and is held beside it.
// Apply again queues it over the server's; discard keeps the server's. With none held, both are
// ErrNoConflict.
func TestAnEventConflictIsAppliedAgainOrDiscarded(t *testing.T) {
	for _, apply := range []bool{true, false} {
		h := newHarness(t)
		work := h.caldav.AddCalendar("Work", davserver.Calendar{})
		h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		s := h.service()
		c := h.coordinator(s)
		c.RefreshAll(h.ctx)
		id := h.all()[0].ID
		if err := s.ApplyEventConflictAgain(h.ctx, id); !errors.Is(err, ErrNoConflict) {
			t.Fatalf("applied with none held: %v", err)
		}
		if err := s.DiscardEventConflict(h.ctx, id); !errors.Is(err, ErrNoConflict) {
			t.Fatalf("discarded with none held: %v", err)
		}
		mine := h.all()[0].Occurrence.Details
		mine.Title = "Mine"
		h.must(h.store.UpdateEvent(h.ctx, id, mine, nil, model.EditScope{}))
		h.caldav.PutEvent(eventText("a", "Theirs", 24, ""), "a", work)
		c.RefreshAll(h.ctx)
		ids, err := s.EventConflicts(h.ctx)
		h.must(err)
		if len(ids) != 1 || ids[0] != id {
			t.Fatalf("conflicts %v", ids)
		}
		held, err := s.HeldEventChanges(h.ctx, id)
		h.must(err)
		if len(held) == 0 || held[len(held)-1].Details == nil || held[len(held)-1].Details.Title != "Mine" {
			t.Fatalf("held %+v", held)
		}
		if apply {
			h.must(s.ApplyEventConflictAgain(h.ctx, id))
			c.RefreshAll(h.ctx)
			if !strings.Contains(h.caldav.Events(work)["a"], "SUMMARY:Mine") {
				t.Errorf("applied again, the server holds %q", h.caldav.Events(work)["a"])
			}
		} else {
			h.must(s.DiscardEventConflict(h.ctx, id))
			if got := h.all()[0].Occurrence.Details.Title; got != "Theirs" {
				t.Errorf("discarded, the event is %q", got)
			}
		}
		if ids, err := s.EventConflicts(h.ctx); err != nil || len(ids) != 0 {
			t.Errorf("apply %v: conflicts left %v, %v", apply, ids, err)
		}
	}
}

// A contact's conflict, the same way: listed with the owner's version, applied again or
// discarded; with none held, ErrNoConflict, and an unknown contact ErrNotFound.
func TestAContactConflictIsAppliedAgainOrDiscarded(t *testing.T) {
	for _, apply := range []bool{true, false} {
		h := newHarness(t)
		book := h.carddav.AddBook("Friends", false)
		h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
		s := h.service()
		c := h.coordinator(s)
		c.RefreshAll(h.ctx)
		all, err := listContacts(h.ctx, s, nil, "")
		h.must(err)
		id := all[0].ID
		if _, err := s.ApplyContactConflictAgain(h.ctx, id); !errors.Is(err, ErrNoConflict) {
			t.Fatalf("applied with none held: %v", err)
		}
		if _, err := s.DiscardContactConflict(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an unknown contact: %v", err)
		}
		mine := all[0].Details
		mine.FamilyName = "Mine"
		h.must(h.store.UpdateContact(h.ctx, id, mine))
		h.carddav.PutCard(card("b", "Bo", "Theirs"), "b", book)
		c.RefreshAll(h.ctx)
		conflicts, err := s.ContactConflicts(h.ctx)
		h.must(err)
		if len(conflicts) != 1 || conflicts[0].ID != id || conflicts[0].Conflict == nil {
			t.Fatalf("conflicts %+v", conflicts)
		}
		if apply {
			_, err := s.ApplyContactConflictAgain(h.ctx, id)
			h.must(err)
			c.RefreshAll(h.ctx)
			if !strings.Contains(h.carddav.Cards(book)["b"], "Mine") {
				t.Errorf("applied again, the server holds %q", h.carddav.Cards(book)["b"])
			}
		} else {
			_, err := s.DiscardContactConflict(h.ctx, id)
			h.must(err)
			if got, err := s.Contact(h.ctx, id); err != nil || got.Details.FamilyName != "Theirs" {
				t.Errorf("discarded, the contact is %+v, %v", got.Details, err)
			}
		}
		if left, err := s.ContactConflicts(h.ctx); err != nil || len(left) != 0 {
			t.Errorf("apply %v: conflicts left %v, %v", apply, left, err)
		}
	}
}

// A published calendar: its address must be https or webcal (or loopback http); it is kept only
// in the secret store; the feed's own name is taken when none is given; renamed, recoloured and
// unsubscribed, its address goes from the secret store and its events from the calendar.
func TestASubscriptionKeepsItsAddressOnlyInTheSecretStore(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	fetched := 0
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		mu.Lock()
		defer mu.Unlock()
		fetched++
		return httpserver.Response{Status: 200, Body: []byte(strings.Replace(eventText("p", "Published", 5, ""), "VERSION:2.0",
			"VERSION:2.0\r\nX-WR-CALNAME:Holidays", 1))}
	})
	s := h.service()
	for _, bad := range []string{"ftp://example.org/feed.ics", "http://example.org/feed.ics", "https:///feed.ics", "not an address"} {
		if _, err := s.Subscribe(h.ctx, bad, "", nil); !errors.Is(err, ErrBadAddress) {
			t.Errorf("subscribed to %q: %v", bad, err)
		}
		if _, err := s.PreviewSubscription(h.ctx, bad); !errors.Is(err, ErrBadAddress) {
			t.Errorf("previewed %q: %v", bad, err)
		}
	}
	address := feed.URL + "/feed.ics?token=s3cret"
	preview, err := s.PreviewSubscription(h.ctx, address)
	h.must(err)
	if preview.Name != "Holidays" || preview.Events != 1 {
		t.Errorf("preview %+v", preview)
	}
	if subs, _ := s.Subscribed(h.ctx); len(subs) != 0 {
		t.Fatalf("a preview kept a subscription: %v", subs)
	}
	sub, err := s.Subscribe(h.ctx, address, "", nil)
	h.must(err)
	if sub.Calendar.Name != "Holidays" || sub.Key == "" {
		t.Fatalf("subscribed %+v", sub)
	}
	kept, ok, err := h.secrets.Get(calendar.SubscriptionKey(sub.Key))
	h.must(err)
	if !ok || kept.Reveal() != address {
		t.Errorf("the secret store keeps %q", kept.Reveal())
	}
	if strings.Contains(sub.Host, "token") || sub.FetchedAt == nil {
		t.Errorf("the subscription %+v", sub)
	}
	if all := h.all(); len(all) != 1 || all[0].CalendarID != sub.Calendar.ID {
		t.Errorf("held %v", all)
	}
	renamed, err := s.UpdateSubscription(h.ctx, sub.Calendar.ID, "Days off", 0x123456)
	h.must(err)
	if renamed.Calendar.Name != "Days off" || renamed.Calendar.Color != 0x123456 {
		t.Errorf("renamed %+v", renamed.Calendar)
	}
	if _, err := s.UpdateSubscription(h.ctx, 9999, "x", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown subscription renamed: %v", err)
	}
	named, err := s.Subscribe(h.ctx, address, "Mine", nil)
	h.must(err)
	if named.Calendar.Name != "Mine" {
		t.Errorf("a given name was not kept: %q", named.Calendar.Name)
	}
	h.must(s.Unsubscribe(h.ctx, sub.Calendar.ID))
	if _, ok, _ := h.secrets.Get(calendar.SubscriptionKey(sub.Key)); ok {
		t.Error("the address stays in the secret store")
	}
	for _, e := range h.all() {
		if e.CalendarID == sub.Calendar.ID {
			t.Errorf("an event of the unsubscribed calendar stays: %v", e)
		}
	}
	if err := s.Unsubscribe(h.ctx, sub.Calendar.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("unsubscribed twice: %v", err)
	}
	if err := s.Unsubscribe(h.ctx, h.calendarOf(t, s)); !errors.Is(err, ErrNotFound) {
		t.Errorf("an account's calendar unsubscribed: %v", err)
	}
}

// calendarOf is an account calendar's id, made for the test.
func (h *harness) calendarOf(t *testing.T, s *Service) model.CalendarID {
	t.Helper()
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.coordinator(s).RefreshAll(h.ctx)
	return h.calendarNamed("Work")
}

// A subscription whose feed cannot be read is kept with its failure, and the feed's name not
// read is "Calendar"; without a secret store nothing is kept.
func TestASubscriptionWhoseFeedFailsIsKeptWithItsFailure(t *testing.T) {
	h := newHarness(t)
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response { return httpserver.Response{Status: 404} })
	s := h.service()
	sub, err := s.Subscribe(h.ctx, feed.URL+"/gone.ics", "", nil)
	h.must(err)
	if sub.Calendar.Name != "Calendar" || sub.Failure == "" {
		t.Errorf("kept %+v", sub)
	}
	var failed *calendar.SubscriptionError
	if _, err := s.PreviewSubscription(h.ctx, feed.URL+"/gone.ics"); !errors.As(err, &failed) {
		t.Errorf("a preview of a feed gone: %v", err)
	}
	bare := New(Config{Store: h.store, Now: h.clock.Now, Zone: h.clock.Zone})
	if _, err := bare.Subscribe(h.ctx, feed.URL+"/x.ics", "X", nil); !errors.Is(err, ErrNoSecrets) {
		t.Errorf("without a secret store: %v", err)
	}
	subs, err := bare.Subscribed(h.ctx)
	h.must(err)
	if len(subs) != 1 {
		t.Errorf("%d subscriptions, want only the first", len(subs))
	}
}

// An address the owner typed for the calendars (CalDAV) or contacts (CardDAV) replaces the one
// in use; blanked where one was, the side goes off and what it held goes; a found address off
// the account's domain is used on a yes and dropped on a no.
func TestTheOwnersDAVAddressAndItsConfirmation(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	if len(h.all()) != 1 {
		t.Fatal("not synced")
	}
	h.must(h.setAddress(s, h.account.ID, true, ""))
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if !saved.CalDAVOff || saved.CalDAV != "" || len(h.all()) != 0 {
		t.Fatalf("blanked: off %v, %q, %d held", saved.CalDAVOff, saved.CalDAV, len(h.all()))
	}
	address := h.caldav.URL("/").String()
	h.must(h.setAddress(s, h.account.ID, true, address))
	c.RefreshAll(h.ctx)
	saved, err = h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CalDAVOff || saved.CalDAV != address || len(h.all()) != 1 {
		t.Errorf("typed again: off %v, %q, %d held", saved.CalDAVOff, saved.CalDAV, len(h.all()))
	}

	// A CardDAV address waiting for a yes: a no drops it and, with none in use, turns contacts off.
	saved.CardDAV, saved.CardDAVUnconfirmed = "", h.carddav.URL("/").String()
	h.must(h.store.SaveAccount(h.ctx, saved))
	if _, err := s.ConfirmDAV(h.ctx, h.account.ID, false, false, "https://other.example.org/"); !errors.Is(err, ErrOtherAddress) {
		t.Errorf("an answer for another address: %v", err)
	}
	_, err = s.ConfirmDAV(h.ctx, h.account.ID, false, false, h.carddav.URL("/").String())
	h.must(err)
	saved, err = h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CardDAVUnconfirmed != "" || !saved.CardDAVOff {
		t.Errorf("declined: waiting %q, off %v", saved.CardDAVUnconfirmed, saved.CardDAVOff)
	}
	// A yes uses it; a yes with none waiting changes nothing.
	saved.CardDAVUnconfirmed = h.carddav.URL("/").String()
	h.must(h.store.SaveAccount(h.ctx, saved))
	_, err = s.ConfirmDAV(h.ctx, h.account.ID, false, true, h.carddav.URL("/").String())
	h.must(err)
	saved, err = h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CardDAV != h.carddav.URL("/").String() || saved.CardDAVUnconfirmed != "" || saved.CardDAVOff {
		t.Errorf("confirmed: %q waiting %q off %v", saved.CardDAV, saved.CardDAVUnconfirmed, saved.CardDAVOff)
	}
	_, err = s.ConfirmDAV(h.ctx, h.account.ID, false, true, "")
	h.must(err)
	again, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if again.CardDAV != saved.CardDAV || again.CardDAVOff {
		t.Errorf("a yes to nothing changed the account: %+v", again)
	}
	unknown := model.NewAccountID()
	if err := h.setAddress(s, unknown, true, address); !errors.Is(err, store.ErrNoSuchAccount) {
		t.Errorf("an unknown account's address: %v", err)
	}
	if _, err := s.ConfirmDAV(h.ctx, unknown, true, true, ""); !errors.Is(err, store.ErrNoSuchAccount) {
		t.Errorf("an unknown account confirmed: %v", err)
	}
}

// A side left without an address drops what it still holds on the next refresh, so a drop that
// failed or never came after its address was blanked is made good; a blank side that was never on
// holds nothing and loses nothing.
func TestARefreshDropsWhatASideWithoutAnAddressStillHolds(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	if len(h.all()) != 1 {
		t.Fatal("not synced")
	}
	// The address blanked and kept, and the drop never made.
	a, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	accounts.ApplyDAVAddress(&a, true, "")
	h.must(h.store.SaveAccount(h.ctx, a))
	h.must(s.RefreshParts(h.ctx, a, true, false))
	if n := len(h.all()); n != 0 {
		t.Errorf("%d events held by a side without an address", n)
	}
}

// A calendars address blanked where none ever was leaves the side on, and the next refresh looks for
// one, though it was looked for already.
func TestABlankAddressWhereNoneWasLooksAgain(t *testing.T) {
	h := newHarness(t)
	s := h.service()
	s.mu.Lock()
	s.looked[h.account.ID] = lookup{settled: true}
	s.mu.Unlock()
	h.account.CalDAV = ""
	h.must(s.SideChanged(h.ctx, h.account, true))
	s.mu.Lock()
	_, looked := s.looked[h.account.ID]
	s.mu.Unlock()
	if looked {
		t.Error("no address is looked for again")
	}
}

// Blanking an address of a side that comes over Graph keeps what Graph brought.
func TestBlankingTheDAVAddressOfAGraphSideKeepsItsData(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Friends", false)
	h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	h.account.ContactsVia = model.ContactsViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	h.must(h.setAddress(s, h.account.ID, false, ""))
	if n := h.contacts(); n != 1 {
		t.Errorf("%d contacts held, want the one kept", n)
	}
}

// The changes not yet on the server are counted per side: what would be lost by turning it off.
func TestUnsentChangesAreCountedPerSide(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.carddav.AddBook("Friends", false)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	cal := h.calendarNamed("Work")
	start := fixedNow.Add(2 * time.Hour)
	for _, title := range []string{"One", "Two"} {
		_, err := s.CreateEvent(h.ctx, model.EventDetails{Title: title, Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}, nil, cal)
		h.must(err)
	}
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	_, err = s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo"}, books[0].ID)
	h.must(err)
	if n, err := s.UnsentChanges(h.ctx, h.account.ID, true); err != nil || n != 2 {
		t.Errorf("calendar: %d, %v", n, err)
	}
	if n, err := s.UnsentChanges(h.ctx, h.account.ID, false); err != nil || n != 1 {
		t.Errorf("contacts: %d, %v", n, err)
	}
}

// Switching the contacts to Graph and back drops what the other protocol brought; asking for the
// protocol already in use changes nothing.
func TestSwitchingTheContactsProtocolDropsWhatTheOtherBrought(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Friends", false)
	h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	h.must(s.SetContactsVia(h.ctx, h.account.ID, h.account.ContactsVia))
	if n := h.contacts(); n != 1 {
		t.Fatalf("the same protocol dropped the contacts: %d", n)
	}
	s.cfg.GraphBases = map[model.ProviderID]string{model.Standard: "https://graph.example.org/v1.0/"}
	h.must(s.SetContactsVia(h.ctx, h.account.ID, model.ContactsViaGraph))
	if n := h.contacts(); n != 0 {
		t.Errorf("%d CardDAV contacts stay over Graph", n)
	}
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.ContactsVia != model.ContactsViaGraph {
		t.Errorf("via %q", saved.ContactsVia)
	}
}

// The phone's word of its zone: from then on the events are laid out in it; no zone is ignored.
// A replan and a hand-over of every reminder again keep the same reminders.
func TestTheZoneTheAppGivesIsUsed(t *testing.T) {
	h := newHarness(t)
	s := h.service()
	if s.Zone() != stockholm {
		t.Fatalf("zone %v", s.Zone())
	}
	s.ZoneChanged(h.ctx, nil)
	if s.Zone() != stockholm {
		t.Errorf("no zone moved it to %v", s.Zone())
	}
	tokyo := zone("Asia/Tokyo")
	s.ZoneChanged(h.ctx, tokyo)
	if s.Zone() != tokyo {
		t.Errorf("zone %v, want the app's", s.Zone())
	}
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, "", alarm("-PT15M")...), "a", work)
	h.coordinator(s).RefreshAll(h.ctx)
	before := h.reminders()
	if len(before) != 1 {
		t.Fatalf("reminders %v", before)
	}
	s.RemindersAgain(h.ctx)
	if got := h.reminders(); len(got) != 1 || got[0] != before[0] {
		t.Errorf("handed again: %v, want %v", got, before)
	}
	done, cancel := context.WithCancel(h.ctx)
	cancel()
	s.RemindersAgain(done)
	s.Replan(done)
	if got := h.reminders(); len(got) != 1 {
		t.Errorf("a cancelled replan changed the reminders: %v", got)
	}
	if s.Subscriptions() == nil {
		t.Error("no subscriptions")
	}
}

// A calendar's or the contacts' failure is told the mail coordinator by its kind, so the account
// shows the error it is.
func TestADAVFailureIsTheAccountsErrorByItsKind(t *testing.T) {
	cause := errors.New("cause")
	for _, c := range []struct {
		err  error
		want mail.ErrorKind
	}{
		{&calendar.SyncError{Kind: calendar.KindDAV, Err: cause}, mail.KindDAV},
		{&calendar.SyncError{Kind: calendar.KindGraph, Err: cause}, mail.KindDAV},
		{&calendar.SyncError{Kind: calendar.KindNoPassword, Err: cause}, mail.KindNoPassword},
		{&calendar.SyncError{Kind: calendar.KindNeedsSignIn, Err: cause}, mail.KindNeedsSignIn},
		{&calendar.SyncError{Kind: calendar.KindSecrets, Err: cause}, mail.KindSecrets},
		{&calendar.SyncError{Kind: calendar.KindCancelled, Err: cause}, mail.KindCancelled},
		{&calendar.SyncError{Kind: calendar.KindStore, Err: cause}, mail.KindStore},
		{&contacts.SyncError{Kind: contacts.KindDAV, Err: cause}, mail.KindDAV},
		{&contacts.SyncError{Kind: contacts.KindNoPassword, Err: cause}, mail.KindNoPassword},
		{&contacts.SyncError{Kind: contacts.KindNeedsSignIn, Err: cause}, mail.KindNeedsSignIn},
		{&contacts.SyncError{Kind: contacts.KindSecrets, Err: cause}, mail.KindSecrets},
		{&contacts.SyncError{Kind: contacts.KindCancelled, Err: cause}, mail.KindCancelled},
		{context.Canceled, mail.KindCancelled},
		{cause, mail.KindStore},
	} {
		var got *mail.SyncError
		if !errors.As(asMail(c.err), &got) || got.Kind != c.want {
			t.Errorf("%v: %+v, want kind %v", c.err, got, c.want)
		}
	}
	if asMail(nil) != nil {
		t.Error("no failure is one")
	}
}

// setAddress is the owner's typed CalDAV (calendars) or CardDAV address kept as accounts.set keeps
// it: applied to the stored account, saved, and the side told.
func (h *harness) setAddress(s *Service, id model.AccountID, calendars bool, address string) error {
	a, err := h.store.Account(h.ctx, id)
	if err != nil {
		return err
	}
	accounts.ApplyDAVAddress(&a, calendars, address)
	if err := h.store.SaveAccount(h.ctx, a); err != nil {
		return err
	}
	return s.SideChanged(h.ctx, a, calendars)
}

// listContacts is every contact the Contacts tab's list holds, read page by page.
func listContacts(ctx context.Context, s *Service, books []model.AddressBookID, text string) ([]model.Contact, error) {
	var all []model.Contact
	var at ContactPlace
	for {
		page, next, more, err := s.ListContactsAfter(ctx, books, text, at, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		at = next
	}
}

// storedContacts is every contact the store holds that the list shows, read page by page.
func storedContacts(ctx context.Context, st *store.Store) ([]model.Contact, error) {
	var all []model.Contact
	var at store.ContactAt
	for {
		page, next, more, err := st.ContactsAfter(ctx, nil, "", at, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		at = next
	}
}

// The owner's yes to an address found off the account's domain takes the password along to it.
func TestConfirmingAnAddressTakesThePasswordAlong(t *testing.T) {
	h := newHarness(t, options{noCardDAV: true})
	h.must(accounts.KeepSecret(h.secrets, accounts.PasswordKey(h.account.ID), h.account, model.NewSecret(imapserver.Password)))
	waiting := h.account
	waiting.CardDAVUnconfirmed = "https://dav.example.net/card/"
	h.must(h.store.SaveAccount(h.ctx, waiting))
	kept, err := h.service().ConfirmDAV(h.ctx, h.account.ID, false, true, waiting.CardDAVUnconfirmed)
	h.must(err)
	if c, err := h.accounts.Credentials(h.ctx, kept); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Errorf("the confirmed address: %v", err)
	}
}
