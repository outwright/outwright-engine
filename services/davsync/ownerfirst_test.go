// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// ownersWrites runs change while fetching ahead writes groups of bodies in a loop, and fails the
// test unless every write change makes is the owner's and the first of them waits for one group at
// most. The reminders s plans on its own goroutine are settled first: their write would wait at the
// gate beside fetching ahead's.
func ownersWrites(h *harness, s *Service, change func()) {
	h.t.Helper()
	h.must(s.SettleReminders(wait.Context(h.t)))
	folders, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	if len(folders) == 0 {
		h.t.Fatal("no folders")
	}
	ids, err := h.store.UpsertMessages(h.ctx, folders[0].ID, []model.MessageRow{{UID: 90_000, Thread: "ahead",
		From: model.Address{Email: "bo@example.org"}, Subject: "Ahead", Date: fixedNow, InboxClass: model.InboxFocused}})
	h.must(err)
	var mu sync.Mutex
	var seen []store.GateEvent
	// One group of bodies is held in the gate while another waits behind it, until the change's
	// first write waits too: it must go before the waiting group.
	hold := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(hold) })
	defer letGo()
	var holding atomic.Bool
	holding.Store(true)
	h.store.WatchGate(func(e store.GateEvent) {
		mu.Lock()
		seen = append(seen, e)
		mu.Unlock()
		if e.Op == "set bodies" && !e.Leave && holding.CompareAndSwap(true, false) {
			<-hold
		}
	})
	defer h.store.WatchGate(nil)
	// Fetching ahead stops however the test ends, so a failure leaves nothing writing.
	var stop atomic.Bool
	defer stop.Store(true)
	var ahead sync.WaitGroup
	for range 2 {
		ahead.Go(func() {
			for !stop.Load() {
				_ = h.store.SetBodies(h.ctx, []store.BodyWrite{{ID: ids[0], Raw: []byte("Subject: a\r\n\r\nahead\r\n"),
					Facts: store.BodyFacts{IndexText: "ahead"}}})
			}
		})
	}
	wait.Until(h.t, "a group held in the gate and another waiting", func() bool { return !holding.Load() && h.store.GateWaiters() == 1 })
	mu.Lock()
	asked := len(seen) - 1
	mu.Unlock()
	changed := make(chan struct{})
	go func() {
		defer close(changed)
		change()
	}()
	wait.Until(h.t, "the change's first write waiting at the gate", func() bool { return h.store.GateWaiters() == 2 })
	letGo()
	wait.Recv(h.t, "the change's end", changed)
	stop.Store(true)
	wait.Returns(h.t, "fetching ahead stopped", ahead.Wait)
	mu.Lock()
	defer mu.Unlock()
	groups, owners := 0, 0
	for _, e := range seen[asked:] {
		switch {
		case e.Leave:
		case e.Op == "set bodies":
			if owners == 0 {
				groups++
			}
		default:
			owners++
			if !e.First {
				h.t.Errorf("a write of the change (%q) was not the owner's", e.Op)
			}
		}
	}
	if owners == 0 {
		h.t.Error("the change wrote nothing")
	}
	if groups > 1 {
		h.t.Errorf("the change waited for %d groups of fetching ahead, want 1 at most", groups)
	}
}

// An event the owner makes is written as the owner's, before the next group of fetching ahead.
func TestOwnersEventGoesBeforeTheNextGroup(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	cal := h.calendarNamed("Work")
	start := fixedNow.Add(2 * time.Hour)
	ownersWrites(h, s, func() {
		_, err := s.CreateEvent(h.ctx, model.EventDetails{Title: "Lunch", Start: model.UTCTime(start),
			End: model.UTCTime(start.Add(time.Hour))}, nil, cal)
		h.must(err)
	})
}

// A contact the owner makes is written as the owner's, before the next group of fetching ahead.
func TestOwnersContactGoesBeforeTheNextGroup(t *testing.T) {
	h := newHarness(t)
	h.carddav.AddBook("Friends", false)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	ownersWrites(h, s, func() {
		_, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo"}, books[0].ID)
		h.must(err)
	})
}
