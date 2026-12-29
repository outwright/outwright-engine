// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// heldTimes records the release times a run of the queue told (Config.Held).
type heldTimes struct {
	mu    sync.Mutex
	times []time.Time
}

func (h *heldTimes) note(t time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.times = append(h.times, t)
}

func (h *heldTimes) all() []time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.times)
}

// heldSyncer is a syncer whose held sends are told to told, the folders read and the Inbox synced.
func (h *harness) heldSyncer(told *heldTimes) *Syncer {
	h.t.Helper()
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, Held: told.note})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	must(h.t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	return s
}

// heldSend is a send of the draft held until at.
func heldSend(draft model.MessageID, at time.Time) model.Action {
	a := model.Send(draft)
	a.HoldUntil = at.Unix()
	return a
}

func (h *harness) queuedActions() []model.Action {
	h.t.Helper()
	p, err := h.store.Pending(ctx(), h.account.ID, 100)
	must(h.t, err)
	out := make([]model.Action, 0, len(p))
	for _, c := range p {
		out = append(out, c.Action)
	}
	return out
}

// heldCoordinator is a started coordinator on a moving clock whose queue runs as soon as a change
// is queued; its held sends' waits are left for the test to fire.
func (h *harness) heldCoordinator() (*Coordinator, *testClock) {
	h.t.Helper()
	h.synced()
	clock := &testClock{now: fixedNow}
	h.paces.atOnce()
	c, _ := h.coordinator(clock.shape)
	h.start(c)
	return c, clock
}

// keepHeld writes a message to Bo and queues its send held for hold.
func (h *harness) keepHeld(c *Coordinator, hold time.Duration) (model.MessageID, int64) {
	h.t.Helper()
	d, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, To: []string{"bo@example.org"}, Subject: "Plans"}, 0)
	must(h.t, err)
	id, queued, err := c.KeepDraftHeld(ctx(), d, true, hold)
	must(h.t, err)
	if queued == 0 {
		h.t.Fatal("no change queued")
	}
	return id, queued
}
