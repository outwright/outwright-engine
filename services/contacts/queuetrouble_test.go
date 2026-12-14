// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// A server's trouble with an owner's change (#273): a throttle, maintenance or a timeout (429, 503,
// 408) never counts against the change, which waits and goes once the server takes it; the server's
// own failure (another 5xx, which may be lasting) counts at most once an hour, other trouble at most
// once per ten minutes, so a burst of runs does not fail the change and a lasting one does not hold
// the queue for ever.

// testClock is a clock the test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// queuedEditOnAClock is queuedEdit with a syncer on a clock the test moves.
func queuedEditOnAClock(t *testing.T) (*harness, *Syncer, *testClock) {
	t.Helper()
	h := withContacts(t, true, true)
	queuedEdit(h)
	c := &testClock{now: time.Unix(1_793_966_400, 0)}
	return h, NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: c.Now}), c
}

func TestADAVContactChangeTheServerKeepsPuttingOffNeverFails(t *testing.T) {
	for _, status := range []int{503, 429, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, s, c := queuedEditOnAClock(t)
			h.server.FailWrites(status, 3*serverAttempts*lasting(status))
			for range 3 * serverAttempts {
				_ = s.RunChanges(h.ctx)
				c.pass(time.Hour)
			}
			bo := h.contactNamed("Bo Berg")
			if bo.ChangeFailed || len(h.pending()) != 1 {
				t.Fatalf("failed %v, %d pending", bo.ChangeFailed, len(h.pending()))
			}
			h.must(s.RunChanges(h.ctx))
			if bo := h.contactNamed("Bo Berg"); bo.ChangeFailed || len(h.pending()) != 0 {
				t.Fatalf("not sent: %d pending", len(h.pending()))
			}
		})
	}
}

func TestALastingServerFailureFailsTheContactChangeAfterHourlyTriesAndTheQueueGoesOn(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	h.server.PutCard(card("a", "Al", "Ek", ""), "a", book)
	c := &testClock{now: time.Unix(1_793_966_400, 0)}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: c.Now})
	h.must(s.Sync(h.ctx))
	// The queue goes by the contacts' ids: the next write fails the one ahead, the other waits.
	ahead, behind := "Bo Berg", "Al Ek"
	if h.contactNamed(behind).ID < h.contactNamed(ahead).ID {
		ahead, behind = behind, ahead
	}
	for _, name := range []string{ahead, behind} {
		edited := h.contactNamed(name).Details
		edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
		h.must(h.store.UpdateContact(h.ctx, h.contactNamed(name).ID, edited))
	}
	// Every ten minutes for the hours of all its counts but the last: counted once an hour.
	for range 6 * (serverAttempts - 1) {
		h.server.FailWrites(500, 1)
		_ = s.RunChanges(h.ctx)
		c.pass(10 * time.Minute)
		if h.contactNamed(ahead).ChangeFailed || len(h.pending()) != 2 {
			t.Fatalf("failed early: %v, %d pending", h.contactNamed(ahead).ChangeFailed, len(h.pending()))
		}
	}
	h.server.FailWrites(500, 1)
	_ = s.RunChanges(h.ctx)
	if !h.contactNamed(ahead).ChangeFailed {
		t.Fatal("a lasting 500 never fails the change")
	}
	if len(h.pending()) != 0 || h.contactNamed(behind).ChangeFailed {
		t.Fatalf("the change behind it not sent: %d pending", len(h.pending()))
	}
}

func TestADAVServersOtherTroubleCountsOnceInTenMinutesForAContact(t *testing.T) {
	h, s, c := queuedEditOnAClock(t)
	h.server.FailWrites(423, 1_000)
	for range 3 * serverAttempts {
		_ = s.RunChanges(h.ctx)
		c.pass(time.Second)
	}
	for try := 2; try < serverAttempts; try++ {
		c.pass(10 * time.Minute)
		_ = s.RunChanges(h.ctx)
		if h.contactNamed("Bo Berg").ChangeFailed {
			t.Fatalf("failed at try %d", try)
		}
	}
	c.pass(10 * time.Minute)
	_ = s.RunChanges(h.ctx)
	if !h.contactNamed("Bo Berg").ChangeFailed || len(h.pending()) != 0 {
		t.Fatalf("not failed after its tries: %d pending", len(h.pending()))
	}
}

// graphEdited is Bo with an edit queued on Graph.
func graphEdited(t *testing.T) (*graphHarness, *GraphSyncer) {
	t.Helper()
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	edited := h.only().Details
	edited.FamilyName = "Later"
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, edited))
	return h, s
}

func TestAGraphContactChangeGraphKeepsPuttingOffNeverFails(t *testing.T) {
	for _, status := range []int{503, 429, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, s := graphEdited(t)
			for range 3 * serverAttempts {
				for range lastingPost(status) {
					h.graph.FailNext(status)
				}
				_ = s.RunChanges(h.ctx)
				h.clock.offset.Add(int64(11 * time.Minute))
			}
			if h.only().ChangeFailed || h.pendingCount() != 1 {
				t.Fatalf("failed %v, %d pending", h.only().ChangeFailed, h.pendingCount())
			}
			h.must(s.RunChanges(h.ctx))
			if h.firstServer("surname") != "Later" {
				t.Fatal("not sent")
			}
		})
	}
}

func TestGraphsOtherTroubleCountsOnceInTenMinutesForAContact(t *testing.T) {
	h, s := graphEdited(t)
	for range 3 * serverAttempts {
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		h.clock.offset.Add(int64(time.Second))
	}
	for try := 2; try < serverAttempts; try++ {
		h.clock.offset.Add(int64(10 * time.Minute))
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		if h.only().ChangeFailed {
			t.Fatalf("failed at try %d", try)
		}
	}
	h.clock.offset.Add(int64(10 * time.Minute))
	h.graph.FailNext(423)
	_ = s.RunChanges(h.ctx)
	if !h.only().ChangeFailed || h.pendingCount() != 0 {
		t.Fatalf("not failed after its tries: %d pending", h.pendingCount())
	}
}

func TestAPhotoGraphKeepsPuttingOffIsNeverGivenUp(t *testing.T) {
	for _, status := range []int{503, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := withGraphContacts(t)
			s, _ := h.syncedBo()
			bo := h.only()
			for range 3 * serverAttempts {
				h.graph.FailNextPhoto(status)
			}
			h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
			for range 3 * serverAttempts {
				_ = s.RunChanges(h.ctx)
				h.clock.offset.Add(int64(11 * time.Minute))
			}
			if h.only().ChangeFailed {
				t.Fatal("given up")
			}
			h.must(s.RunChanges(h.ctx))
			waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
			h.must(err)
			if len(waiting) != 0 || h.only().ChangeFailed {
				t.Fatalf("%d waiting", len(waiting))
			}
		})
	}
}

func TestALastingGraphFailureFailsTheContactChangeAfterHourlyTries(t *testing.T) {
	h, s := graphEdited(t)
	for range 6 * (serverAttempts - 1) {
		h.graph.FailNext(500)
		_ = s.RunChanges(h.ctx)
		h.clock.offset.Add(int64(10 * time.Minute))
		if h.only().ChangeFailed || h.pendingCount() != 1 {
			t.Fatalf("failed early: %v, %d pending", h.only().ChangeFailed, h.pendingCount())
		}
	}
	h.graph.FailNext(500)
	_ = s.RunChanges(h.ctx)
	if !h.only().ChangeFailed || h.pendingCount() != 0 {
		t.Fatalf("a lasting 500 never fails the change: %d pending", h.pendingCount())
	}
}

func TestAPhotoGraphKeepsRefusingCountsOnceInTenMinutes(t *testing.T) {
	h := withGraphContacts(t)
	s, _ := h.syncedBo()
	bo := h.only()
	for range 10 * serverAttempts {
		h.graph.FailNextPhoto(423)
	}
	h.must(h.store.UpdateContactAndPhoto(h.ctx, bo.ID, bo.Details, ownPhoto))
	for range 3 * serverAttempts {
		_ = s.RunChanges(h.ctx)
		h.clock.offset.Add(int64(time.Second))
	}
	for try := 2; try < serverAttempts; try++ {
		h.clock.offset.Add(int64(10 * time.Minute))
		_ = s.RunChanges(h.ctx)
		if h.only().ChangeFailed {
			t.Fatalf("given up at try %d", try)
		}
	}
	h.clock.offset.Add(int64(10 * time.Minute))
	_ = s.RunChanges(h.ctx)
	if !h.only().ChangeFailed {
		t.Fatal("not given up after its tries")
	}
	if n := len(h.requests(http.MethodPut)); n == 0 {
		t.Fatal("never tried")
	}
}
