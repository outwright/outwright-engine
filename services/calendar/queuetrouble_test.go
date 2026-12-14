// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// A server's trouble with an owner's change (#273): a throttle, maintenance or a timeout (429, 503,
// 408) never counts against the change, which waits and goes once the server takes it; the server's
// own failure (another 5xx, which may be lasting) counts at most once an hour, other trouble at most
// once per ten minutes, so a burst of runs does not fail the change and a lasting one does not hold
// the queue for ever.

// pass moves the clock on by d.
func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// refusingWrites answers every PUT and DELETE with its status while one is set, only those whose
// path holds only when that is set; anything else goes to the server.
type refusingWrites struct {
	next   http.RoundTripper
	status atomic.Int64
	only   string
}

func (w *refusingWrites) RoundTrip(r *http.Request) (*http.Response, error) {
	status := int(w.status.Load())
	if status == 0 || (r.Method != http.MethodPut && r.Method != http.MethodDelete) ||
		(w.only != "" && !strings.Contains(r.URL.Path, w.only)) {
		return w.next.RoundTrip(r)
	}
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return &http.Response{StatusCode: status, Status: fmt.Sprint(status), Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")),
		Request: r}, nil
}

// refusedRename is an event renamed by the owner, its change queued, and a syncer whose writes
// refusal answers.
func refusedRename(t *testing.T) (*calHarness, *Syncer, *refusingWrites, model.EventID) {
	t.Helper()
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	refusal := &refusingWrites{next: http.DefaultTransport}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }, HTTP: &http.Client{Transport: refusal}})
	h.sync(s)
	held := h.event("Planning")
	details := held.Occurrence.Details
	details.Title = "Mine"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, details, nil, model.EditScope{}))
	return h, s, refusal, held.ID
}

func TestADAVChangeTheServerKeepsPuttingOffNeverFails(t *testing.T) {
	for _, status := range []int{503, 429, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, s, refusal, id := refusedRename(t)
			refusal.status.Store(int64(status))
			for range 3 * serverAttempts {
				_ = s.RunChanges(h.ctx)
				h.clock.pass(time.Hour)
			}
			if h.eventByID(id).ChangeFailed || h.pending() != 1 {
				t.Fatalf("failed %v, %d pending", h.eventByID(id).ChangeFailed, h.pending())
			}
			refusal.status.Store(0)
			h.runChanges(s)
			if h.pending() != 0 || h.event("Mine").ChangeFailed {
				t.Fatalf("not sent: %d pending", h.pending())
			}
		})
	}
}

func TestALastingServerFailureFailsTheChangeAfterHourlyTriesAndTheQueueGoesOn(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("first", "Planning", 24, ""), "first", work)
	h.server.PutEvent(eventText("second", "Review", 48, ""), "second", work)
	refusal := &refusingWrites{next: http.DefaultTransport}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }, HTTP: &http.Client{Transport: refusal}})
	h.sync(s)
	// The queue goes by the events' ids, which follow the order the sync kept them in: the server
	// refuses the one ahead, so the other waits behind it.
	ahead, behind, aheadPath := "Planning", "Review", "first"
	if h.event("Review").ID < h.event("Planning").ID {
		ahead, behind, aheadPath = "Review", "Planning", "second"
	}
	refusal.only = aheadPath
	for title, to := range map[string]string{ahead: "Mine", behind: "Ours"} {
		held := h.event(title)
		details := held.Occurrence.Details
		details.Title = to
		h.must(h.store.UpdateEvent(h.ctx, held.ID, details, nil, model.EditScope{}))
	}
	first := h.event("Mine").ID
	refusal.status.Store(500)
	// Every ten minutes for the hours of all its counts but the last: counted once an hour.
	for range 6 * (serverAttempts - 1) {
		_ = s.RunChanges(h.ctx)
		h.clock.pass(10 * time.Minute)
		if h.eventByID(first).ChangeFailed || h.pending() != 2 {
			t.Fatalf("failed early: %v, %d pending", h.eventByID(first).ChangeFailed, h.pending())
		}
	}
	_ = s.RunChanges(h.ctx)
	if !h.eventByID(first).ChangeFailed {
		t.Fatal("a lasting 500 never fails the change")
	}
	if h.pending() != 0 || h.event("Ours").ChangeFailed {
		t.Fatalf("the change behind it not sent: %d pending", h.pending())
	}
}

func TestADAVServersOtherTroubleCountsOnceInTenMinutes(t *testing.T) {
	h, s, refusal, id := refusedRename(t)
	refusal.status.Store(423)
	for range 3 * serverAttempts {
		_ = s.RunChanges(h.ctx)
		h.clock.pass(time.Second)
	}
	for try := 2; try < serverAttempts; try++ {
		h.clock.pass(10 * time.Minute)
		_ = s.RunChanges(h.ctx)
		if h.eventByID(id).ChangeFailed {
			t.Fatalf("failed at try %d", try)
		}
	}
	h.clock.pass(10 * time.Minute)
	_ = s.RunChanges(h.ctx)
	if !h.eventByID(id).ChangeFailed || h.pending() != 0 {
		t.Fatalf("not failed after its tries: %d pending", h.pending())
	}
}

// graphRenamed is Lunch renamed by the owner, its change queued, and a syncer on a clock the test
// moves.
func graphRenamed(t *testing.T) (*graphHarness, *GraphSyncer, *clock) {
	t.Helper()
	h := withGraphCalendar(t)
	h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	c := &clock{now: graphNow}
	s := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
		Now: c.Now, Zone: func() *time.Location { return graphStockholm }})
	t.Cleanup(s.Retire)
	return h, s, c
}

func TestAGraphChangeGraphKeepsPuttingOffNeverFails(t *testing.T) {
	for _, status := range []int{503, 429, 408} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h, s, c := graphRenamed(t)
			for range 3 * serverAttempts {
				for range lastingPost(status) {
					h.graph.FailNext(status)
				}
				_ = s.RunChanges(h.ctx)
				c.pass(time.Hour)
			}
			if h.heldEvent("Mine").ChangeFailed || h.pendingChanges() != 1 {
				t.Fatalf("failed %v, %d pending", h.heldEvent("Mine").ChangeFailed, h.pendingChanges())
			}
			h.must(s.RunChanges(h.ctx))
			if h.pendingChanges() != 0 || h.heldEvent("Mine").ChangeFailed {
				t.Fatalf("not sent: %d pending", h.pendingChanges())
			}
		})
	}
}

func TestALastingGraphFailureFailsTheChangeAfterHourlyTriesAndTheQueueGoesOn(t *testing.T) {
	h := withGraphCalendar(t)
	h.started(h.lunch(), h.standup())
	// The queue goes by the events' ids: the one ahead is "Mine", the one the next write fails.
	ahead, behind := "Lunch", "Standup"
	if h.heldEvent("Standup").ID < h.heldEvent("Lunch").ID {
		ahead, behind = "Standup", "Lunch"
	}
	h.rename(h.heldEvent(ahead), "Mine")
	h.rename(h.heldEvent(behind), "Ours")
	c := &clock{now: graphNow}
	s := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
		Now: c.Now, Zone: func() *time.Location { return graphStockholm }})
	t.Cleanup(s.Retire)
	for range 6 * (serverAttempts - 1) {
		h.graph.FailNext(500)
		_ = s.RunChanges(h.ctx)
		c.pass(10 * time.Minute)
		if h.heldEvent("Mine").ChangeFailed || h.pendingChanges() != 2 {
			t.Fatalf("failed early: %v, %d pending", h.heldEvent("Mine").ChangeFailed, h.pendingChanges())
		}
	}
	h.graph.FailNext(500)
	_ = s.RunChanges(h.ctx)
	if !h.heldEvent("Mine").ChangeFailed {
		t.Fatal("a lasting 500 never fails the change")
	}
	if h.pendingChanges() != 0 || h.heldEvent("Ours").ChangeFailed {
		t.Fatalf("the change behind it not sent: %d pending", h.pendingChanges())
	}
}

func TestGraphsOtherTroubleCountsOnceInTenMinutes(t *testing.T) {
	h, s, c := graphRenamed(t)
	for range 3 * serverAttempts {
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		c.pass(time.Second)
	}
	for try := 2; try < serverAttempts; try++ {
		c.pass(10 * time.Minute)
		h.graph.FailNext(423)
		_ = s.RunChanges(h.ctx)
		if h.heldEvent("Mine").ChangeFailed {
			t.Fatalf("failed at try %d", try)
		}
	}
	c.pass(10 * time.Minute)
	h.graph.FailNext(423)
	_ = s.RunChanges(h.ctx)
	if !h.heldEvent("Mine").ChangeFailed || h.pendingChanges() != 0 {
		t.Fatalf("not failed after its tries: %d pending", h.pendingChanges())
	}
}
