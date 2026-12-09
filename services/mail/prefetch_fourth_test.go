// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// A message that lands while a pass runs at the total, dated a little after now (the server's
// clock ahead), is fetched once and keeps its body: the pass does not drop what it just kept, and
// ends.
func TestAMessageArrivingDuringAPassAtTheTotalKeepsItsBody(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 30, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	var landed model.MessageID
	asked := map[model.MessageID]int{}
	s.answer = func(id model.MessageID) (int, error) {
		asked[id]++
		if asked[id] > 3 {
			return 0, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}
		}
		if landed == 0 {
			got, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderInbox).ID, []model.MessageRow{{UID: 9, Thread: "tl",
				From: model.Address{Email: "bo@example.org"}, Subject: "Landed", Date: clock.get().Add(30 * time.Second),
				InboxClass: model.InboxFocused}})
			must(t, err)
			landed = got[0]
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	if asked[landed] != 1 || !h.hasBody(landed) {
		t.Fatalf("the message that landed was asked %d times, held %v", asked[landed], h.hasBody(landed))
	}
}

// A message dated a little after now (a server's clock ahead) is fetched ahead and kept; one dated
// far ahead (no clock is that wrong) is left for the owner to open.
func TestAMessageDatedAheadOfNowIsFetchedOnlyALittleAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	// An hour ahead, ten years ahead, and a month old.
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: -1.0 / 24},
		heldRow{kind: model.FolderInbox, uid: 2, days: -3650},
		heldRow{kind: model.FolderInbox, uid: 3, days: 30, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[2], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	got := s.askedFor()
	if len(got) == 0 || got[0] != ids[0] || !h.hasBody(ids[0]) || slices.Contains(got, ids[1]) {
		t.Fatalf("asked %v, the hour ahead held %v", got, h.hasBody(ids[0]))
	}
}

// Messages whose server gives them otherwise than whole, a few in a row, pause the account as a
// throttle does, and the journal says so (by code).
func TestUnfitMessagesInARowPauseTheAccountAndAreNoted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range 5 {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i + 1)})
	}
	ids := h.hold(rows...)
	s.answer = func(model.MessageID) (int, error) { return 0, errUnfitAhead }
	c, r := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[:refusalsInARow]) {
		t.Fatalf("asked %v", got)
	}
	if !slices.Contains(r.syncNotes(), AreaFetchAhead+":"+CodeUnfitAhead) {
		t.Errorf("notes %v", r.syncNotes())
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Errorf("asked again at once: %v", got)
	}
}

// A size the server gives that the bytes pass ends the reading there: the body is not read whole
// to find it out.
func TestASizeThePassedBytesEndTheReadingAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(largeMail("large"), "INBOX")
	h.imap.ReportSizesAs(1000)
	s := h.synced()
	id := h.inboxIDs()["large"]
	before := h.imap.RangeReads()
	if _, err := s.prefetchBody(ctx(), id, 4*prefetchChunk); err == nil || h.hasBody(id) {
		t.Fatalf("a size the bytes passed: %v", err)
	}
	if n := h.imap.RangeReads() - before; n != 1 {
		t.Errorf("%d ranges read", n)
	}
}

// Mail gone from the server (deleted elsewhere meanwhile) is no refusal in a row: the pass goes on,
// over IMAP and over JMAP alike.
func TestMailGoneMeanwhileDoesNotPauseThePass(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]error{
		"imap": &SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone},
		"jmap": &SyncError{Kind: KindJMAP, Err: jmap.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			var rows []heldRow
			for i := range 5 {
				rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i + 1)})
			}
			ids := h.hold(rows...)
			s.answer = func(id model.MessageID) (int, error) {
				if id != ids[4] {
					return 0, gone
				}
				return 0, nil
			}
			c, _ := h.coordinator()
			c.prefetch(ctx(), s)
			if got := s.askedFor(); !slices.Equal(got, ids) || !h.hasBody(ids[4]) {
				t.Fatalf("asked %v", got)
			}
		})
	}
}

// Bodies let go of elsewhere during a pass (Trash emptied, mail moved away), as their sync tells,
// give their room back within the pass.
func TestRoomFreedElsewhereDuringAPassIsUsed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	trash := h.hold(heldRow{kind: model.FolderTrash, uid: 1, days: 0.5})
	must(t, h.store.SetBody(ctx(), trash[0], bigBody, store.BodyFacts{}))
	h.enqueue(model.SetFlagged(trash[0], true)) // a change waiting: its body cannot make room
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	first := true
	s.answer = func(model.MessageID) (int, error) {
		if first {
			// The Trash emptied elsewhere, its sync telling the mail gone.
			first = false
			trashFolder := h.folder(model.FolderTrash).ID
			must(t, h.store.RemoveMessages(ctx(), trashFolder, []uint32{1}))
			c.mailChanged(h.account.ID, Change{Folder: trashFolder, Removed: trash})
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) || !h.hasBody(ids[1]) {
		t.Fatalf("held %v %v after the Trash was emptied", h.hasBody(ids[0]), h.hasBody(ids[1]))
	}
}
