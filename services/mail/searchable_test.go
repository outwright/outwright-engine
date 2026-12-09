// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
)

// What search finds (#237): mail on its way in is found once a pass of fetching ahead brought its
// body; mail kept without its body on purpose is found by what is stored; Junk never.

// searched is how many messages a search of text finds in the store.
func (h *harness) searched(text string) int {
	h.t.Helper()
	found, err := h.store.Search(ctx(), h.account.ID, text, storeFilter(), 10)
	must(h.t, err)
	return len(found)
}

// A message synced while fetching ahead is on is found once a pass brought its body: by its subject
// and by its body's words.
func TestMailOnItsWayInIsFoundOnceItsBodyCame(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Zebrafinch quarterly", body: "The numbat budget"}.bytes(), "INBOX")
	s := h.synced()
	if n := h.searched("zebrafinch"); n != 0 {
		t.Fatalf("found %d on its way in", n)
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	for _, word := range []string{"zebrafinch", "numbat"} {
		if n := h.searched(word); n != 1 {
			t.Fatalf("%q finds %d once its body came", word, n)
		}
	}
}

// With fetching ahead off, a message synced is found by what is stored at once.
func TestMailSyncedWithFetchingAheadOffIsFoundAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	h.imap.Deliver(msg{subject: "Zebrafinch quarterly"}.bytes(), "INBOX")
	h.synced()
	if n := h.searched("zebrafinch"); n != 1 {
		t.Fatalf("found %d", n)
	}
}

// Mail that waited for its body while fetching ahead is held off (a metered connection it may not
// use) is found by what is stored once a pass finds it held off; a server asking to wait leaves it
// on its way.
func TestMailHeldOffIsFoundByWhatIsStored(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "Zebrafinch quarterly"}.bytes(), "INBOX")
	s := h.synced()
	must(t, h.store.SetFetchAheadOnMetered(ctx(), false))
	c, _ := h.coordinator()
	c.mu.Lock()
	c.aheadPaused[h.account.ID] = fixedNow.Add(prefetchBackoff)
	c.mu.Unlock()
	c.prefetch(ctx(), s)
	if n := h.searched("zebrafinch"); n != 0 {
		t.Fatalf("found %d while the server asks to wait", n)
	}
	c.mu.Lock()
	delete(c.aheadPaused, h.account.ID)
	c.mu.Unlock()
	c.SetMetered(true)
	c.prefetch(ctx(), s)
	if n := h.searched("zebrafinch"); n != 1 {
		t.Fatalf("found %d once held off", n)
	}
}

// A message moved out of Junk holding its body is found again by its body's words after a pass.
func TestMailMovedOutOfJunkIsFoundByItsBody(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.Deliver(msg{subject: "Zebrafinch quarterly", body: "The numbat budget"}.bytes(), "INBOX")
	s := h.synced()
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	id := h.rows(model.FolderInbox)[0].ID
	_, err := h.store.Enqueue(ctx(), model.Move(id, model.FolderJunk))
	must(t, err)
	if n := h.searched("numbat"); n != 0 {
		t.Fatalf("found %d in Junk", n)
	}
	_, err = h.store.Enqueue(ctx(), model.Move(id, model.FolderInbox))
	must(t, err)
	c.prefetch(ctx(), s)
	if n := h.searched("numbat"); n != 1 {
		t.Fatalf("found %d once moved out of Junk", n)
	}
}

// A search on the server finds a message in the window it brings in before a sync did, with
// fetching ahead on: what it brought in is matched by what is stored, never left waiting for its
// body and let go.
func TestAServerSearchFindsMailInTheWindowNotSyncedYet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	h.imap.Deliver(msg{subject: "budget recent", date: daysAgo(1)}.bytes(), "INBOX")
	got := co.SearchServer(ctx(), query(t, "budget"), 10, SearchWatch{})
	if want := []string{"budget recent"}; !slices.Equal(h.foundSubjects(got.Found), want) {
		t.Errorf("found %v, want %v", h.foundSubjects(got.Found), want)
	}
}

// A message whose body the server refuses, and one in a folder the server will not open for
// fetching ahead, are found by what is stored once the pass they were refused in ends.
func TestMailTheServerWillNotGiveIsFoundByWhatIsStored(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1, awaits: true},
		heldRow{kind: model.FolderSent, uid: 1, days: 1, awaits: true},
	)
	if n := h.searched("hej"); n != 0 {
		t.Fatalf("found %d on their way in", n)
	}
	s.answer = func(id model.MessageID) (int, error) {
		if id == ids[0] {
			return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrNo}
		}
		return 0, &folderRefusal{err: &SyncError{Kind: KindIMAP, Err: imap.ErrNo}}
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if n := h.searched("hej"); n != 2 {
		t.Fatalf("found %d once the server would not give them", n)
	}
}

// A message no pass would fetch (older than the window) is found by what is stored though the pass
// is cut off before its end (a phone sent to the background).
func TestMailNotToBeFetchedIsSettledThoughThePassIsCutOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1, awaits: true},
		heldRow{kind: model.FolderInbox, uid: 2, days: 400, awaits: true},
	)
	run, cut := context.WithCancel(ctx())
	defer cut()
	s.answer = func(model.MessageID) (int, error) {
		cut()
		return 0, &SyncError{Kind: KindCancelled, Err: context.Canceled}
	}
	c, _ := h.coordinator()
	c.prefetch(run, s)
	if n := h.searched("hej"); n != 1 {
		t.Fatalf("found %d, want the older one", n)
	}
}
