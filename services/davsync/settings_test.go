// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// TestDAVSettingsAndDiscards is the owner's settings of an account's calendar and contacts (their
// addresses, protocols and on and off), the contacts as the app reads them, and the failed changes
// and conflicts the owner settles, on one account.
func TestDAVSettingsAndDiscards(t *testing.T) {
	h := newHarness(t)
	s := h.service()
	c := h.coordinator(s)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	friends := h.carddav.AddBook("Friends", false)
	h.carddav.AddBook("Directory", true)

	if !t.Run("the account's addresses and protocols are read, and an unknown account is not found", func(t *testing.T) {
		h.account.Addresses = nil
		h.must(h.store.SaveAccount(h.ctx, h.account))
		address, err := s.AccountAddress(h.ctx, h.account.ID)
		h.must(err)
		if address != h.account.Email {
			t.Errorf("address %q", address)
		}
		if via, err := s.CalendarVia(h.ctx, h.account.ID); err != nil || via == model.CalendarViaGraph {
			t.Errorf("calendar via %q, %v", via, err)
		}
		unknown := model.NewAccountID()
		for name, err := range map[string]error{
			"address":   func() error { _, err := s.AccountAddress(h.ctx, unknown); return err }(),
			"addresses": func() error { _, err := s.AccountAddresses(h.ctx, unknown); return err }(),
			"contacts":  func() error { _, err := s.ContactsVia(h.ctx, unknown); return err }(),
			"calendar":  func() error { _, err := s.CalendarVia(h.ctx, unknown); return err }(),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s of an unknown account: %v", name, err)
			}
		}
		// The protocol is Graph only where the provider has it; a refused switch drops nothing.
		h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		c.RefreshAll(h.ctx)
		if err := s.SetCalendarVia(h.ctx, h.account.ID, model.CalendarViaGraph); !errors.Is(err, ErrNoGraph) {
			t.Fatalf("Graph without one: %v", err)
		}
		if err := s.SetContactsVia(h.ctx, h.account.ID, model.ContactsViaGraph); !errors.Is(err, ErrNoGraph) {
			t.Fatalf("Graph without one: %v", err)
		}
		if len(h.all()) != 1 {
			t.Fatal("a refused switch dropped the calendars")
		}
	}) {
		return
	}

	if !t.Run("CalDAV and CardDAV turned off are asked nothing more and their data goes, turned on they look again, and turning contacts off during a sync keeps them off", func(t *testing.T) {
		h.must(s.SetCalendarOn(h.ctx, h.account.ID, false))
		if len(h.all()) != 0 {
			t.Errorf("still held after turning it off: %v", h.all())
		}
		cal, card := len(h.caldav.Requests()), len(h.carddav.Requests())
		c.RefreshAll(h.ctx)
		if len(h.caldav.Requests()) != cal || len(h.carddav.Requests()) == card {
			t.Errorf("CalDAV was asked %d more times, CardDAV %d", len(h.caldav.Requests())-cal, len(h.carddav.Requests())-card)
		}
		if saved, err := h.store.Account(h.ctx, h.account.ID); err != nil || !saved.CalDAVOff || saved.CalDAV == "" {
			t.Errorf("off %v, the address kept %q", saved.CalDAVOff, saved.CalDAV)
		}
		h.must(s.SetCalendarOn(h.ctx, h.account.ID, true))
		c.RefreshAll(h.ctx)
		if len(h.all()) != 1 {
			t.Errorf("held after turning it on: %v", h.all())
		}
		h.carddav.PutCard(card3("c1", "Bo Ek"), "c1", friends)
		c.RefreshAll(h.ctx)
		if h.contacts() == 0 {
			t.Fatal("no contacts held")
		}
		h.must(s.SetContactsOn(h.ctx, h.account.ID, false))
		if n := h.contacts(); n != 0 {
			t.Errorf("still held %d after turning them off", n)
		}
		before := len(h.carddav.Requests())
		c.RefreshAll(h.ctx)
		if n := len(h.carddav.Requests()); n != before {
			t.Errorf("CardDAV was asked %d more times", n-before)
		}
		books, err := s.AddressBooks(h.ctx)
		h.must(err)
		if _, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo"}, 1); !errors.Is(err, ErrNotFound) || len(books) != 0 {
			t.Errorf("an account turned off lists %d books, and queued a contact: %v", len(books), err)
		}
		h.must(s.SetContactsOn(h.ctx, h.account.ID, true))
		c.RefreshAll(h.ctx)
		if h.contacts() == 0 {
			t.Error("the contacts did not come back")
		}
	}) {
		return
	}

	if !t.Run("contacts are read as the app shows them, with a photo kept and replaced", func(t *testing.T) {
		h.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL:bo@example.org"), "b", friends)
		h.carddav.PutCard(card("a", "Ann", "Ek", "EMAIL:ann@example.org"), "a", friends)
		h.carddav.PutCard(card("z", "Cid", "Ahl"), "z", friends)
		c.RefreshAll(h.ctx)
		books, err := s.AddressBooks(h.ctx)
		h.must(err)
		var friendsID, directory model.AddressBookID
		for _, b := range books {
			if b.Name == "Friends" {
				friendsID = b.ID
			} else {
				directory = b.ID
			}
		}
		listed, err := listContacts(h.ctx, s, []model.AddressBookID{friendsID}, "")
		h.must(err)
		if len(listed) < 3 || listed[0].Details.FamilyName != "Ahl" {
			t.Fatalf("listed %d, first %q: want them by family name", len(listed), listed[0].Details.FamilyName)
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
		photo := pngPhoto(t)
		id, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Pho"}, photo, friendsID)
		h.must(err)
		if got, err := s.ContactPhoto(h.ctx, id, false); err != nil || !bytes.Equal(got, photo) {
			t.Errorf("the photo read back is %d bytes, want %d, %v", len(got), len(photo), err)
		}
		h.must(s.UpdateContactAndPhoto(h.ctx, id, model.ContactDetails{GivenName: "Pho", FamilyName: "Berg"}, nil))
		if got, err := s.ContactPhoto(h.ctx, id, false); err != nil || got != nil {
			t.Errorf("the photo stays after it was taken away: %d bytes, %v", len(got), err)
		}
		if _, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Ann"}, nil, directory); !errors.Is(err, ErrNotEditable) {
			t.Errorf("made in a read-only book: %v", err)
		}
		if _, err := s.CreateContactWithPhoto(h.ctx, model.ContactDetails{GivenName: "Ann"}, nil, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("made in an unknown book: %v", err)
		}
		if err := s.RetryFailedContactPhoto(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("retried an unknown contact: %v", err)
		}
		if err := s.DiscardFailedContactChange(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("discarded an unknown contact's change: %v", err)
		}
		h.must(s.RetryFailedContactPhoto(h.ctx, id))
		h.must(s.DiscardFailedContactChange(h.ctx, id))
		if got, err := s.Contact(h.ctx, id); err != nil || got.Details.FamilyName != "Berg" {
			t.Errorf("after a retry and a discard of nothing: %+v, %v", got.Details, err)
		}
		if n, err := s.UnsentChanges(h.ctx, h.account.ID, false); err != nil || n == 0 {
			t.Errorf("%d unsent, %v: the create is no longer queued", n, err)
		}
		h.carddav.FailWrites(0, 0)
	}) {
		return
	}

	if !t.Run("a failed change is given up for the server's version, and a conflict is applied again or discarded, for an event and a contact", func(t *testing.T) {
		h.carddav.PutCard(card("f1", "Fail", "Berg"), "f1", friends)
		c.RefreshAll(h.ctx)
		all, err := listContacts(h.ctx, s, nil, "fail")
		h.must(err)
		contact := all[0]
		h.carddav.FailWrites(403, 100)
		edited := contact.Details
		edited.FamilyName = "Mine"
		h.must(s.UpdateContact(h.ctx, contact.ID, edited))
		c.RefreshAll(h.ctx)
		held, err := s.Contact(h.ctx, contact.ID)
		h.must(err)
		if !held.ChangeFailed {
			t.Fatalf("the refused change is not marked failed: %+v", held)
		}
		h.carddav.FailWrites(0, 0)
		h.must(s.DiscardFailedContactChange(h.ctx, contact.ID))
		if back, err := s.Contact(h.ctx, contact.ID); err != nil || back.ChangeFailed || back.Details.FamilyName != "Berg" {
			t.Errorf("after the discard: %+v, %v", back.Details, err)
		}

		h.caldav.PutEvent(eventText("e1", "Event failed", 24, ""), "e1", work)
		c.RefreshAll(h.ctx)
		var event model.CalendarEvent
		for _, e := range h.all() {
			if e.Occurrence.Details.Title == "Event failed" {
				event = e
			}
		}
		h.must(s.DiscardFailedChange(h.ctx, event.ID))
		if err := s.DiscardFailedChange(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown event: %v", err)
		}
		h.caldav.MakeReadOnly(work)
		d := event.Occurrence.Details
		d.Title = "Event mine"
		h.must(s.UpdateEvent(h.ctx, event.ID, d, nil, model.EditScope{}))
		c.RefreshAll(h.ctx)
		failed := false
		for _, e := range h.all() {
			failed = failed || (e.ID == event.ID && e.ChangeFailed)
		}
		h.must(s.DiscardFailedChange(h.ctx, event.ID))
		restored := false
		for _, e := range h.all() {
			restored = restored || (e.ID == event.ID && !e.ChangeFailed && e.Occurrence.Details.Title == "Event failed")
		}
		if !failed || !restored {
			t.Errorf("failed %v, restored %v", failed, restored)
		}

		// Conflicts: applied again, they reach the server; discarded, the server's version stays.
		for _, apply := range []bool{true, false} {
			name := map[bool]string{true: "Again", false: "Dropped"}[apply]
			ev := h.caldav.AddCalendar("Conflicts "+name, davserver.Calendar{})
			h.caldav.PutEvent(eventText("x"+name, "Event "+name, 24, ""), "x"+name, ev)
			h.carddav.PutCard(card("y"+name, "Bo", name), "y"+name, friends)
			c.RefreshAll(h.ctx)
			var id model.EventID
			for _, e := range h.all() {
				if e.Occurrence.Details.Title == "Event "+name {
					id = e.ID
				}
			}
			if err := s.ApplyEventConflictAgain(h.ctx, id); !errors.Is(err, ErrNoConflict) {
				t.Fatalf("applied with none held: %v", err)
			}
			if err := s.DiscardEventConflict(h.ctx, id); !errors.Is(err, ErrNoConflict) {
				t.Fatalf("discarded with none held: %v", err)
			}
			mine := event.Occurrence.Details
			mine.Title = "Mine " + name
			h.must(h.store.UpdateEvent(h.ctx, id, mine, nil, model.EditScope{}))
			h.caldav.PutEvent(eventText("x"+name, "Theirs "+name, 24, ""), "x"+name, ev)
			bo := contactNamed(t, h, "Bo "+name)
			own := bo.Details
			own.FamilyName = "Mine " + name
			h.must(h.store.UpdateContact(h.ctx, bo.ID, own))
			h.carddav.PutCard(card("y"+name, "Bo", "Theirs "+name), "y"+name, friends)
			c.RefreshAll(h.ctx)
			held, err := s.HeldEventChanges(h.ctx, id)
			h.must(err)
			if len(held) == 0 || held[len(held)-1].Details == nil || held[len(held)-1].Details.Title != "Mine "+name {
				t.Fatalf("held %+v", held)
			}
			if apply {
				h.must(s.ApplyEventConflictAgain(h.ctx, id))
				_, err := s.ApplyContactConflictAgain(h.ctx, bo.ID)
				h.must(err)
				c.RefreshAll(h.ctx)
				if !strings.Contains(h.caldav.Events(ev)["x"+name], "SUMMARY:Mine") || !strings.Contains(h.carddav.Cards(friends)["y"+name], "Mine") {
					t.Errorf("applied again, the server holds %q and %q", h.caldav.Events(ev)["x"+name], h.carddav.Cards(friends)["y"+name])
				}
			} else {
				h.must(s.DiscardEventConflict(h.ctx, id))
				_, err := s.DiscardContactConflict(h.ctx, bo.ID)
				h.must(err)
				if got, err := s.Contact(h.ctx, bo.ID); err != nil || got.Details.FamilyName != "Theirs "+name {
					t.Errorf("discarded, the contact is %+v, %v", got.Details, err)
				}
			}
		}
		if ids, err := s.EventConflicts(h.ctx); err != nil || len(ids) != 0 {
			t.Errorf("conflicts left %v, %v", ids, err)
		}
		if left, err := s.ContactConflicts(h.ctx); err != nil || len(left) != 0 {
			t.Errorf("contact conflicts left %v, %v", left, err)
		}
	}) {
		return
	}

	t.Run("the zone the app gives is used, a cancelled replan changes nothing", func(t *testing.T) {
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
		if s.Subscriptions() == nil {
			t.Error("no subscriptions")
		}
	})
}

func card3(uid, name string) string {
	return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + name + "\r\nEMAIL:" + uid + "@example.org\r\nEND:VCARD\r\n"
}

func contactNamed(t *testing.T, h *harness, name string) model.Contact {
	t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	for _, c := range all {
		if c.Details.Name() == name {
			return c
		}
	}
	t.Fatalf("no contact %q", name)
	return model.Contact{}
}
