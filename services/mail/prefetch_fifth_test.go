// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// At the total, the bodies a pass kept make no room: older mail, read mail and other folders'
// mail are not fetched past the total (but for the one message the total may be passed by).
func TestWhatAPassKeptMakesNoRoomForMore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 5},
		heldRow{kind: model.FolderInbox, uid: 2, days: 6},
		heldRow{kind: model.FolderInbox, uid: 3, days: 1, read: true},
		heldRow{kind: model.FolderInbox, uid: 4, days: 2, read: true},
		heldRow{kind: model.FolderSent, uid: 1, days: 0.5, read: true},
		heldRow{kind: model.FolderSent, uid: 2, days: 3, read: true},
	)
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	held, err := h.store.BodyBytes(ctx())
	must(t, err)
	if most := int64(2<<20) + int64(len(bigBody)); held > most {
		t.Fatalf("held %d bytes, more than %d; asked %v", held, most, s.askedFor())
	}
}

// Gone from the server, by its word, a few in a row is no more than a server that refuses: past
// goneInARow the pass pauses.
func TestTheServerSayingMailIsGoneEveryTimePausesThePass(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{
		"imap":  &SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone},
		"graph": &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNotFound}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			var rows []heldRow
			for i := range goneInARow + 5 {
				rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i+1) / 10})
			}
			ids := h.hold(rows...)
			s.answer = func(model.MessageID) (int, error) { return 0, err }
			c, _ := h.coordinator()
			c.prefetch(ctx(), s)
			if got := s.askedFor(); !slices.Equal(got, ids[:goneInARow]) {
				t.Fatalf("asked %d, want %d", len(got), goneInARow)
			}
		})
	}
}

// An account whose server gave mail otherwise than whole and paused for it marks its unfit mail
// for longer, and pauses longer, each time.
func TestAnAccountPausedForUnfitMailWaitsLongerEachTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range 3 * refusalsInARow {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i+1) / 10})
	}
	ids := h.hold(rows...)
	s.answer = func(model.MessageID) (int, error) { return 0, errUnfitAhead }
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	c.prefetch(ctx(), s) // marked a day, paused prefetchBackoff
	clock.add(prefetchBackoff)
	c.prefetch(ctx(), s) // marked a week, paused twice as long
	clock.add(prefetchBackoff)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 2*refusalsInARow {
		t.Fatalf("asked %d, want the second pause to last longer", len(got))
	}
	// A day later the first ones are asked for again; the week's are not.
	clock.add(24 * time.Hour)
	fetchable, err := h.store.BodiesToFetch(ctx(), h.account.ID, daysAgo(90), clock.get(), 10, nil, 100)
	must(t, err)
	if !slices.Contains(fetchable, ids[0]) || slices.Contains(fetchable, ids[refusalsInARow]) {
		t.Fatalf("fetchable after a day: %v", fetchable)
	}
}

// A body a pass fetched that is dated a few hours ahead is not let go of first by the next pass,
// nor fetched again.
func TestABodyDatedHoursAheadIsNotFetchedAgainAtTheTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: -20.0 / 24}, heldRow{kind: model.FolderInbox, uid: 2, days: 10})
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	fresh := h.hold(heldRow{kind: model.FolderInbox, uid: 3, days: 0.1})
	c.prefetch(ctx(), s)
	got := s.askedFor()
	if n := len(slices.DeleteFunc(slices.Clone(got), func(id model.MessageID) bool { return id != ids[0] })); n != 1 {
		t.Fatalf("the body twenty hours ahead was fetched %d times: %v", n, got)
	}
	if !h.hasBody(ids[0]) || !h.hasBody(fresh[0]) {
		t.Errorf("held %v %v", h.hasBody(ids[0]), h.hasBody(fresh[0]))
	}
}

// Bodies spared for being read that fill the total alone make room too, read longest ago first.
func TestReadBodiesThatFillTheTotalMakeRoomToo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 20, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 30, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetBody(ctx(), ids[2], bigBody, store.BodyFacts{}))
	must(t, h.store.MarkOpened(ctx(), ids[2:], fixedNow.Add(-2*time.Hour)))
	must(t, h.store.MarkOpened(ctx(), ids[1:2], fixedNow.Add(-time.Hour)))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) {
		t.Fatal("new mail found no room among bodies read")
	}
	if body, _ := h.store.Body(ctx(), ids[2]); len(body) == len(bigBody) {
		t.Error("the body read longest ago stayed")
	}
}
