// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
	"github.com/outwright/outwright-engine/store"
)

// bodyOf is a body of about mb megabytes.
func bodyOf(mb float64) []byte {
	return append([]byte("From: bo@example.org\r\n\r\n"), bytes.Repeat([]byte("x"), int(mb*(1<<20)))...)
}

// Bodies spared for being opened go only while they alone come to the total: one fewer than that
// and they stay, though the total is still passed by others that cannot go.
func TestOnlyAsManySparedBodiesGoAsTheyPassTheTotalBy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 20, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 21, read: true},
		heldRow{kind: model.FolderInbox, uid: 4, days: 22, read: true},
		heldRow{kind: model.FolderInbox, uid: 5, days: 23, read: true},
	)
	for _, id := range ids[1:4] {
		must(t, h.store.SetBody(ctx(), id, bodyOf(0.8), store.BodyFacts{}))
	}
	must(t, h.store.MarkOpened(ctx(), ids[1:4], fixedNow.Add(-time.Hour)))
	must(t, h.store.SetBody(ctx(), ids[4], bigBody, store.BodyFacts{}))
	h.enqueue(model.SetFlagged(ids[4], true)) // it cannot go
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	gone := 0
	for _, id := range ids[1:4] {
		if !h.hasBody(id) {
			gone++
		}
	}
	if gone != 1 {
		t.Fatalf("%d opened bodies went, want one", gone)
	}
}

// An account that cannot reach its server holds more than the total: another still fetches its
// new mail, in place of its own older bodies.
func TestAnAccountOverTheTotalByOthersMailStillSwapsItsOwn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 30, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 31, read: true},
		heldRow{kind: model.FolderInbox, uid: 4, days: 32, read: true},
	)
	for _, id := range ids[1:] {
		must(t, h.store.SetBody(ctx(), id, bigBody, store.BodyFacts{}))
	}
	other := model.NewAccount(model.NewAccountID(), "bo@example.org", h.account.IMAP, h.account.SMTP)
	must(t, h.store.SaveAccount(ctx(), other))
	must(t, h.store.ReplaceFolders(ctx(), other.ID, []model.Folder{
		{Account: other.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	hers, err := h.store.UpsertMessages(ctx(), folders[0].ID, []model.MessageRow{{UID: 1, Thread: "tz",
		From: model.Address{Email: "bo@example.org"}, Subject: "Hers", Date: daysAgo(40), InboxClass: model.InboxFocused}})
	must(t, err)
	must(t, h.store.SetBody(ctx(), hers[0], bodyOf(3), store.BodyFacts{}))
	must(t, h.store.SetFetchAheadMessageMB(ctx(), 1))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) {
		t.Fatal("the new mail was not fetched while another account held more than the total")
	}
}

// Held past the total by more than a message, room for one is made before the next body is fetched.
func TestRoomIsMadeBeforeFetchingWhenFarPastTheTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range 5 {
		rows = append(rows, heldRow{kind: model.FolderArchive, uid: uint32(i + 1), days: float64(20 + i), read: true})
	}
	old := h.hold(rows...)
	for _, id := range old {
		must(t, h.store.SetBody(ctx(), id, bigBody, store.BodyFacts{}))
	}
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	must(t, h.store.SetFetchAheadMessageMB(ctx(), 1))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	var atFetch int64
	s.answer = func(model.MessageID) (int, error) {
		n, err := h.store.BodyBytes(ctx())
		must(t, err)
		atFetch = n
		return 0, nil
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	// Room for one message (the 1 MB cap) was made first: one body of a little over 1 MB went, not
	// more.
	if before := int64(5 * len(bigBody)); atFetch != before-int64(len(bigBody)) {
		t.Fatalf("held %d bytes when the body was fetched, %d before", atFetch, before)
	}
}

// Spared bodies between the total and the total plus a message still count as coming to the
// total: they make room far past it.
func TestSparedBodiesPastTheTotalMakeRoomFarPastIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 20, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 21, read: true},
		heldRow{kind: model.FolderInbox, uid: 4, days: 22, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[1], bodyOf(0.75), store.BodyFacts{}))
	must(t, h.store.SetBody(ctx(), ids[2], bodyOf(0.75), store.BodyFacts{}))
	must(t, h.store.MarkOpened(ctx(), ids[1:3], fixedNow.Add(-time.Hour)))
	must(t, h.store.SetBody(ctx(), ids[3], bigBody, store.BodyFacts{}))
	h.enqueue(model.SetFlagged(ids[3], true))
	must(t, h.store.SetFetchAheadMessageMB(ctx(), 1))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) {
		t.Fatal("no room was made from the spared bodies")
	}
}

// heldMeanwhile is a syncer that finds each body held already (an open got there first).
type heldMeanwhile struct{ *aheadSyncer }

func (m *heldMeanwhile) FetchAhead(ctx context.Context, _ model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	return aheadOneByOne(ctx, ids, ask, func(ctx context.Context, id model.MessageID, _ int) (kept, error) {
		return m.held(ctx, id)
	})
}

func (m *heldMeanwhile) held(ctx context.Context, id model.MessageID) (kept, error) {
	return kept{}, m.store.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), store.BodyFacts{})
}

// A body found held already is no body fetched: the account's pauses for unfit mail do not start
// over.
func TestABodyFoundHeldDoesNotStartTheUnfitPausesOver(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range refusalsInARow {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i + 1)})
	}
	h.hold(rows...)
	s.answer = func(model.MessageID) (int, error) { return 0, errUnfitAhead }
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	c.prefetch(ctx(), s)
	clock.add(prefetchBackoff)
	h.hold(heldRow{kind: model.FolderInbox, uid: 9, days: 0.5})
	c.prefetch(ctx(), &heldMeanwhile{s})
	c.mu.Lock()
	n := c.unfitPauses[h.account.ID]
	c.mu.Unlock()
	if n != 1 {
		t.Fatalf("pauses for unfit mail %d after a body found held, want 1", n)
	}
}

// Every body of a pass is fetched under the pass's word whether it may go on.
func TestAPassFetchesUnderItsGoOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !s.fetchedOnGoOn || s.fetchedOther {
		t.Fatal("a body was fetched without the pass's goOn")
	}
}

// A message the owner answers or forwards is marked opened: its body is spared when room is made.
func TestAForwardedOriginalIsSpared(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("forward me"), "INBOX")
	s := h.synced()
	id := h.inboxIDs()["forward me"]
	c, _ := h.coordinator()
	h.running(c, s)
	if _, err := c.Compose(ctx(), writing.Request{Kind: writing.KindForward, From: id, To: []string{"carl@example.org"}, Owner: true}, 0); err != nil {
		t.Fatal(err)
	}
	if _, dropped, err := h.store.DropOldestBody(ctx(), store.DropRule{Before: fixedNow.Add(time.Hour), Now: fixedNow,
		Accounts: []model.AccountID{h.account.ID}, Spared: fixedNow.Add(-time.Hour)}); err != nil || dropped {
		t.Fatalf("the forwarded original was not spared: %v %v", dropped, err)
	}
}
