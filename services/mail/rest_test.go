// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Mark all read over more messages than SQLite takes variables in one statement marks every one.
func TestMarkAllReadMarksAMailboxOverTheVariableLimit(t *testing.T) {
	h := newHarness(t)
	ids := heldMail(h, 20_000)
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	inbox := h.folder(model.FolderInbox)
	if _, err := c.MarkAllRead(ctx(), inbox.ID); err != nil {
		t.Fatal(err)
	}
	c.Wait()
	n, err := h.store.UnreadCountIn(ctx(), inbox.ID)
	must(t, err)
	if n != 0 {
		t.Errorf("%d of %d messages still unread", n, len(ids))
	}
}

// restHeld holds the first group of a change's rest (op written in the owners' rest class) at the
// gate until released, telling when it got there.
type restHeld struct {
	op      string
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func holdTheRest(h *harness, op string) *restHeld {
	r := &restHeld{op: op, reached: make(chan struct{}), release: make(chan struct{})}
	h.store.WatchGate(func(e store.GateEvent) {
		if e.Op != r.op || e.First || e.Leave {
			return
		}
		held := false
		r.once.Do(func() { held = true })
		if held {
			close(r.reached)
			<-r.release
		}
	})
	h.t.Cleanup(func() { h.store.WatchGate(nil) })
	return r
}

func (r *restHeld) reachedWithin(t *testing.T) {
	t.Helper()
	wait.Recv(t, "the rest to begin", r.reached)
}

// unreadIn is how many messages of the folder are unread.
func unreadIn(h *harness, folder model.FolderID) int {
	h.t.Helper()
	n, err := h.store.UnreadCountIn(ctx(), folder)
	must(h.t, err)
	return n
}

// The rest of mark all read that a pause cut short is finished after the resume.
func TestTheRestOfMarkAllReadFinishesAfterAPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(300, 10)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	inbox := h.folder(model.FolderInbox)
	wait.Until(t, "300 unread held", func() bool { return unreadIn(h, inbox.ID) == 300 })
	hold := holdTheRest(h, "enqueue")
	if _, err := c.MarkAllRead(ctx(), inbox.ID); err != nil {
		t.Fatal(err)
	}
	hold.reachedWithin(t)
	paused := make(chan error, 1)
	pctx := wait.Context(t)
	go func() { paused <- c.Pause(pctx) }()
	wait.Until(t, "the pause to begin", c.Paused)
	close(hold.release)
	must(t, wait.Recv(t, "the pause", paused))
	if n := unreadIn(h, inbox.ID); n == 0 {
		t.Fatal("the pause did not cut the rest short: the test proves nothing")
	}
	must(t, c.Resume(ctx()))
	wait.Until(t, "every message read after the resume", func() bool { return unreadIn(h, inbox.ID) == 0 })
}

// The rest of mark all read that the engine's end cut short (a crash) is finished at the next start.
func TestTheRestOfMarkAllReadFinishesAfterARestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(300, 10)
	c, _ := h.coordinator()
	h.synced()
	inbox := h.folder(model.FolderInbox)
	hold := holdTheRest(h, "enqueue")
	if _, err := c.MarkAllRead(ctx(), inbox.ID); err != nil {
		t.Fatal(err)
	}
	hold.reachedWithin(t)
	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	wait.Until(t, "the end to begin", func() bool { return c.stopped.Err() != nil })
	close(hold.release)
	wait.Recv(t, "the end", stopped)
	if n := unreadIn(h, inbox.ID); n == 0 {
		t.Fatal("the end did not cut the rest short: the test proves nothing")
	}
	again, _ := h.coordinator()
	h.start(again)
	wait.Until(t, "every message read after the restart", func() bool { return unreadIn(h, inbox.ID) == 0 })
}

// The rest of sorting a sender that a pause cut short is finished after the resume.
func TestTheRestOfSortingASenderFinishesAfterAPause(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(300, 10)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	inbox := h.folder(model.FolderInbox)
	wait.Until(t, "300 unread held", func() bool { return unreadIn(h, inbox.ID) == 300 })
	rows := h.storedInbox()
	sender := rows[0].From.Email
	other := func() int {
		n := 0
		for _, r := range h.storedInbox() {
			if r.InboxClass == model.InboxOther {
				n++
			}
		}
		return n
	}
	hold := holdTheRest(h, "set override")
	if _, err := c.SetFocus(ctx(), sender, model.InboxOther); err != nil {
		t.Fatal(err)
	}
	hold.reachedWithin(t)
	paused := make(chan error, 1)
	pctx := wait.Context(t)
	go func() { paused <- c.Pause(pctx) }()
	wait.Until(t, "the pause to begin", c.Paused)
	close(hold.release)
	must(t, wait.Recv(t, "the pause", paused))
	if n := other(); n == len(rows) {
		t.Fatal("the pause did not cut the rest short: the test proves nothing")
	}
	must(t, c.Resume(ctx()))
	wait.Until(t, "every message of the sender sorted after the resume", func() bool { return other() == len(rows) })
}

// Work a command leaves behind it after Stop began is not started: nothing writes to the store
// once the coordinator has stopped, and Stop never races a goroutine added to what it waits for.
func TestNoWorkBeginsOnceStopped(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 3)
	c, _ := h.coordinator()
	var wrote atomic.Int64
	h.store.WatchGate(func(e store.GateEvent) {
		if e.Op == "mark opened" || e.Op == "owe rest" || e.Op == "enqueue" || e.Op == "set override" {
			wrote.Add(1)
		}
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { c.MarkOpened(ctx(), ids) })
	}
	c.Stop()
	wg.Wait()
	wrote.Store(0)
	c.MarkOpened(ctx(), ids)
	c.payRest(ctx(), store.Rest{Kind: store.RestRead, Folder: h.folder(model.FolderInbox).ID, Held: ids[0]})
	c.Wait()
	if n := wrote.Load(); n != 0 {
		t.Errorf("%d writes after the coordinator stopped", n)
	}
}

// A change the store took is cued and told even when its caller's ctx ends just after it is
// written: the queue sends it soon, and the lists show it.
func TestAChangeCancelledAfterItIsWrittenIsStillCued(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 3)
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	h.store.WatchGate(func(e store.GateEvent) {
		if e.Op == "enqueue" && e.Leave {
			cancel()
		}
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	var mu sync.Mutex
	cued, told := 0, 0
	q := &Queue{Store: h.store,
		Changed: func(model.AccountID) { mu.Lock(); cued++; mu.Unlock() },
		Mail:    func(model.AccountID, Change) { mu.Lock(); told++; mu.Unlock() }}
	ops := make([]Op, len(ids))
	for i, id := range ids {
		ops[i] = Op{Actions: []model.Action{model.SetRead(id, true)}}
	}
	if _, err := q.DoAll(run, ops); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if cued == 0 || told == 0 {
		t.Errorf("cued %d times, told %d times: want both", cued, told)
	}
}
