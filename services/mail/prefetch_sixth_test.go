// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// passEnds runs a pass and fails the test when it has not ended within a few seconds.
func passEnds(t *testing.T, c *Coordinator, s mailSyncer) {
	t.Helper()
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(done)
		c.prefetch(ctx, s)
	}()
	wait.Recv(t, "the pass to end", done)
}

// At the total, with the clock standing still, mail dated ahead of it ends the pass.
func TestMailDatedAheadAtTheTotalEndsThePass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: -1.0 / 24},
		heldRow{kind: model.FolderInbox, uid: 2, days: -2.0 / 24},
		heldRow{kind: model.FolderInbox, uid: 3, days: 30, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[2], bigBody, store.BodyFacts{}))
	h.enqueue(model.SetFlagged(ids[2], true)) // it cannot make room
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	passEnds(t, c, s)
}

// A body let go of to make room is not fetched again: neither in the pass that let it go nor by
// the next.
func TestABodyLetGoOfToMakeRoomIsNotFetchedAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 30})
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	h.hold(heldRow{kind: model.FolderInbox, uid: 3, days: 0.5})
	c.prefetch(ctx(), s)
	if got := s.askedFor(); slices.Contains(got, ids[1]) {
		t.Fatalf("the body let go of was fetched again: %v", got)
	}
}

// An account removed during a pass gives its room back before more is let go of.
func TestAnAccountRemovedDuringAPassGivesItsRoomBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 30, read: true})
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	other := model.NewAccount(model.NewAccountID(), "bo@example.org", h.account.IMAP, h.account.SMTP)
	must(t, h.store.SaveAccount(ctx(), other))
	must(t, h.store.ReplaceFolders(ctx(), other.ID, []model.Folder{
		{Account: other.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	hers, err := h.store.UpsertMessages(ctx(), folders[0].ID, []model.MessageRow{{UID: 1, Thread: "tz",
		From: model.Address{Email: "bo@example.org"}, Subject: "Hers", Date: daysAgo(2), InboxClass: model.InboxFocused}})
	must(t, err)
	must(t, h.store.SetBody(ctx(), hers[0], append(slices.Clone(bigBody), bigBody...), store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 4))
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.replace(h.account.ID, s)
	first := true
	s.answer = func(model.MessageID) (int, error) {
		if first {
			first = false
			must(t, h.store.RemoveAccount(ctx(), other.ID))
			must(t, c.AccountsChanged(ctx()))
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) {
		t.Fatal("the new mail was not fetched")
	}
	if body, _ := h.store.Body(ctx(), ids[1]); len(body) != len(bigBody) {
		t.Fatal("a body was let go of for room the removed account had given back")
	}
}

// The total lowered below what is held: the next body fetched makes room until it is kept again.
func TestALoweredTotalIsMadeRoomForAtTheNextFetch(t *testing.T) {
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
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	held, err := h.store.BodyBytes(ctx())
	must(t, err)
	if held > 2<<20 {
		t.Fatalf("held %d bytes after the total was lowered to 2 MB", held)
	}
}

// The total lowered below what is held by more than a cap: the same, room for one message made
// before the fetch.
func TestATotalLoweredByMoreThanACapIsMadeRoomForAtTheNextFetch(t *testing.T) {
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
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	held, err := h.store.BodyBytes(ctx())
	must(t, err)
	if held > 2<<20 {
		t.Fatalf("held %d bytes after the total was lowered to 2 MB", held)
	}
}

// A twin kept with its mail counts by its own date: an older one is not let go of in the same pass.
func TestAKeptTwinCountsByItsOwnDate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	half := msg{subject: "half", date: daysAgo(1), body: strings.Repeat("abcdefgh", (1<<20)/8*6/10)}.bytes()
	h.imap.Deliver(half, "INBOX")
	h.imap.Deliver(msg{subject: "middle", date: daysAgo(5)}.bytes(), "INBOX", `\Seen`)
	s := h.synced()
	ids := h.inboxIDs()
	row, err := h.store.Message(ctx(), ids["half"])
	must(t, err)
	h.setEmailID(row, "gm:3")
	twin, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderTrash).ID, []model.MessageRow{{UID: 5, Thread: row.Thread,
		From: row.From, Subject: row.Subject, Date: daysAgo(10), InboxClass: model.InboxFocused, EmailID: "gm:3"}})
	must(t, err)
	// At the total before the pass: an older body is held that can go.
	oldest := h.hold(heldRow{kind: model.FolderArchive, uid: 7, days: 60, read: true})
	must(t, h.store.SetBody(ctx(), oldest[0], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(twin[0]) {
		t.Fatal("the twin kept in this pass was let go of")
	}
}

// A body is read range by range only while fetching ahead may go on: told to stop between ranges,
// it keeps nothing.
func TestABodyIsReadOnlyWhileFetchingAheadMayGoOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(largeMail("large"), "INBOX")
	s := h.synced()
	id := h.inboxIDs()["large"]
	asked := 0
	goOn := withGoOn(ctx(), func() bool { asked++; return false })
	if _, err := s.prefetchBody(goOn, id, 4*prefetchChunk); err == nil || h.hasBody(id) || asked != 1 {
		t.Fatalf("read on when told to stop: %v, asked %d", err, asked)
	}
}

// A pass that finds only mail already marked unfit is no success: the next pause for unfit mail
// is still longer.
func TestOnlyUnfitMailLeftIsNoSuccess(t *testing.T) {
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
	c.prefetch(ctx(), s) // paused prefetchBackoff
	clock.add(prefetchBackoff)
	c.prefetch(ctx(), s) // nothing left but unfit mail
	var more []heldRow
	for i := range refusalsInARow {
		more = append(more, heldRow{kind: model.FolderInbox, uid: uint32(10 + i), days: 0.1 * float64(i+1)})
	}
	h.hold(more...)
	s.askedFor()
	c.prefetch(ctx(), s) // paused twice as long
	clock.add(prefetchBackoff)
	h.hold(heldRow{kind: model.FolderInbox, uid: 20, days: 0.01})
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != refusalsInARow {
		t.Fatalf("asked %d, want the pause to have lasted longer", len(got))
	}
}

// A window narrowed during a pass holds from its next batch.
func TestAWindowNarrowedDuringAPassHoldsFromTheNextBatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range prefetchBatch + 5 {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i+1) * 2})
	}
	h.hold(rows...)
	first := true
	s.answer = func(model.MessageID) (int, error) {
		if first {
			first = false
			must(t, h.store.SetSyncWindowDays(ctx(), 30))
		}
		return 0, nil
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	for _, id := range s.askedFor()[prefetchBatch:] {
		row, err := h.store.Message(ctx(), id)
		must(t, err)
		if row.Date.Before(daysAgo(30)) {
			t.Fatalf("asked for mail older than the narrowed window: %v", row.Date)
		}
	}
}

// An invitation fetched ahead goes to the intake at once, before the next message is fetched.
func TestAnInvitationFetchedAheadGoesToTheIntakeAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1, invitation: true}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	comp := &companion{}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Companion = comp })
	seen := false
	s.answer = func(id model.MessageID) (int, error) {
		if id == ids[1] {
			comp.mu.Lock()
			seen = slices.Contains(comp.fetched, ids[0])
			comp.mu.Unlock()
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	if !seen {
		t.Fatal("the invitation reached the intake only after the next message")
	}
}
