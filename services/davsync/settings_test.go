// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// The owner turns the account's calendar off: what was held goes (the server keeps it), and the
// CalDAV server gets no request afterwards; the contacts carry on.
func TestCalDAVTurnedOffIsAskedNothingMore(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	h.carddav.AddBook("Work", false)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	if len(h.all()) != 1 {
		t.Fatalf("held %v", h.all())
	}
	h.must(s.SetCalendarOn(h.ctx, h.account.ID, false))
	if all := h.all(); len(all) != 0 {
		t.Errorf("still held after turning it off: %v", all)
	}
	before, contacts := len(h.caldav.Requests()), len(h.carddav.Requests())
	c.RefreshAll(h.ctx)
	if n := len(h.caldav.Requests()); n != before {
		t.Errorf("CalDAV was asked %d more times", n-before)
	}
	if len(h.carddav.Requests()) == contacts {
		t.Error("the contacts stopped too")
	}
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if !saved.CalDAVOff || saved.CalDAV == "" {
		t.Errorf("off %v, the address kept %q", saved.CalDAVOff, saved.CalDAV)
	}
	// On again: the address kept is used at once.
	h.must(s.SetCalendarOn(h.ctx, h.account.ID, true))
	c.RefreshAll(h.ctx)
	if len(h.all()) != 1 {
		t.Errorf("held after turning it on: %v", h.all())
	}
}

// The same for the contacts: off, CardDAV is asked nothing more and the contacts held go.
func TestCardDAVTurnedOffIsAskedNothingMore(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Work", false)
	h.carddav.PutCard("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c1\r\nFN:Bo Ek\r\nEMAIL:bo@example.org\r\nEND:VCARD\r\n", "c1", book)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	if n := h.contacts(); n != 1 {
		t.Fatalf("held %d contacts", n)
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
}

// SyncCoordinator.lookForDAVAgain: turned back on, the account's DAV servers are looked for again
// on the next refresh, though they were looked for earlier in this process.
func TestTurningCalDAVBackOnLooksForItAgain(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	var mu sync.Mutex
	found, asked := false, 0
	h.accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(u.Path, "/caldav") {
			asked++
			if found {
				return h.caldav.URL("/"), true, true
			}
		}
		return nil, false, true
	}
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	mu.Lock()
	first := asked
	found = true
	mu.Unlock()
	if first == 0 {
		t.Fatal("not looked for at first")
	}
	h.must(s.SetCalendarOn(h.ctx, h.account.ID, false))
	h.must(s.SetCalendarOn(h.ctx, h.account.ID, true))
	c.RefreshAll(h.ctx)
	mu.Lock()
	again := asked
	mu.Unlock()
	if again == first {
		t.Fatal("not looked for again once turned back on")
	}
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CalDAV != h.caldav.URL("/").String() {
		t.Errorf("what was found is not kept: %q", saved.CalDAV)
	}
}

// Calendars and contacts over Graph need the provider's Graph here; switching drops what the other
// protocol brought.
func TestTheProtocolIsGraphOnlyWhereTheProviderHasIt(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.service()
	c := h.coordinator(s)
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
	s.cfg.GraphBases = map[model.ProviderID]string{model.Standard: "https://graph.example.org/v1.0/"}
	h.must(s.SetCalendarVia(h.ctx, h.account.ID, model.CalendarViaGraph))
	if len(h.all()) != 0 {
		t.Error("the CalDAV calendars stay over Graph")
	}
	before := len(h.caldav.Requests())
	c.RefreshAll(h.ctx)
	if n := len(h.caldav.Requests()); n != before {
		t.Errorf("CalDAV was asked %d more times over Graph", n-before)
	}
}

func (h *harness) contacts() int {
	h.t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	return len(all)
}
