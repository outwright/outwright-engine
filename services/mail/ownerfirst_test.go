// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// heldMail is n unread messages in the harness's Inbox, held here only, newest first.
func heldMail(h *harness, n int) []model.MessageID {
	h.t.Helper()
	h.synced()
	inbox := h.folder(model.FolderInbox)
	rows := make([]model.MessageRow, n)
	for i := range rows {
		rows[i] = model.MessageRow{UID: uint32(10_000 + i), Thread: model.ThreadID(fmt.Sprintf("held%d", i)),
			From: model.Address{Email: "bo@example.org"}, Subject: "Held", InboxClass: model.InboxFocused,
			Date: fixedNow.Add(-time.Duration(i) * time.Minute), MessageIDHeader: fmt.Sprintf("<held%d@example.org>", i)}
	}
	ids, err := h.store.UpsertMessages(ctx(), inbox.ID, rows)
	must(h.t, err)
	return ids
}

// gateLog is what the store's write gate saw, in order, with marks of the test's own between.
type gateLog struct {
	mu   sync.Mutex
	seen []store.GateEvent
}

func (l *gateLog) add(e store.GateEvent) {
	l.mu.Lock()
	l.seen = append(l.seen, e)
	l.mu.Unlock()
}

func (l *gateLog) events() []store.GateEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]store.GateEvent(nil), l.seen...)
}

// The owner's change of many messages waits for one group of fetching ahead at most, and is
// written in one transaction of the owner's.
func TestOwnerGoesBeforeTheNextGroup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 300)
	c, _ := h.coordinator()
	log := &gateLog{}
	// A group of bodies held in the gate while the owner's change comes.
	var arm atomic.Bool
	group := newGate(t)
	h.store.WatchGate(func(e store.GateEvent) {
		log.add(e)
		if e.Op == "set bodies" && !e.Leave && arm.CompareAndSwap(true, false) {
			group.pass()
		}
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	// Fetching ahead, a group after another, until the test is done.
	var stop atomic.Bool
	ahead := make(chan struct{})
	go func() {
		defer close(ahead)
		for i := 0; !stop.Load(); i++ {
			_ = h.store.SetBodies(ctx(), []store.BodyWrite{{ID: ids[i%len(ids)], Raw: mail("ahead"),
				Facts: store.BodyFacts{IndexText: "ahead"}}})
		}
	}()
	defer func() { stop.Store(true); <-ahead }()
	wait.Until(t, "fetching ahead never wrote", func() bool { return len(log.events()) > 20 })
	arm.Store(true)
	group.whenReached(t, "a group of fetching ahead in the gate")
	ops := make([]Op, len(ids))
	for i, id := range ids {
		ops[i] = Op{Actions: []model.Action{model.SetRead(id, true)}}
	}
	log.add(store.GateEvent{Op: "the owner"})
	type done struct {
		outcomes []Outcome
		err      error
	}
	changed := make(chan done, 1)
	go func() {
		outcomes, err := c.Queue().DoAll(ctx(), ops)
		changed <- done{outcomes, err}
	}()
	wait.Until(t, "the owner's change to wait for the gate", func() bool { return h.store.GateWaiters() > 0 })
	group.open()
	d := wait.Recv(t, "the owner's change", changed)
	outcomes, err := d.outcomes, d.err
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range outcomes {
		if o.Err != nil {
			t.Fatalf("message %d: %v", i, o.Err)
		}
	}
	stop.Store(true)
	<-ahead
	seen := log.events()
	asked := -1
	for i, e := range seen {
		if e.Op == "the owner" {
			asked = i
		}
	}
	groups, owners := 0, 0
	for _, e := range seen[asked+1:] {
		switch {
		case e.Leave:
		case e.Op == "set bodies" && owners == 0:
			groups++
		case e.Op == "enqueue":
			owners++
			if !e.First {
				t.Error("the owner's change was not written as the owner's")
			}
		}
	}
	if owners != 1 {
		t.Errorf("the owner's change of %d messages took %d transactions, want 1", len(ids), owners)
	}
	if groups > 1 {
		t.Errorf("the owner's change waited for %d groups of fetching ahead, want 1 at most", groups)
	}
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || !row.IsRead {
			t.Fatalf("message %d not marked read: %v", id, err)
		}
	}
}

// A read answers while what it opened is still being kept as opened.
func TestReadDoesNotWaitForMarkOpened(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 3)
	c, _ := h.coordinator()
	release := make(chan struct{})
	written := make(chan store.GateEvent, 1)
	h.store.WatchGate(func(e store.GateEvent) {
		if e.Op != "mark opened" {
			return
		}
		if !e.Leave {
			<-release
			return
		}
		written <- e
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	answered := make(chan struct{})
	go func() {
		c.MarkOpened(ctx(), ids)
		close(answered)
	}()
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()
	// Keeping them as opened is held: a read that waited for it would never answer.
	wait.Recv(t, "the read, which waited for its messages to be kept as opened", answered)
	letGo()
	if e := wait.Recv(t, "the messages to be kept as opened", written); !e.First {
		t.Error("kept as opened outside the owner's class")
	}
	c.Wait()
}

// holdRest holds back every transaction of op after the first, until the call that wrote the first
// has answered (answer): a call that waited for the rest would never answer.
type holdRest struct {
	op       string
	answered chan struct{}
	once     sync.Once
	writes   atomic.Int64
}

func newHoldRest(t *testing.T, op string) *holdRest {
	r := &holdRest{op: op, answered: make(chan struct{})}
	t.Cleanup(r.answer)
	return r
}

func (r *holdRest) answer() { r.once.Do(func() { close(r.answered) }) }

func (r *holdRest) watch(e store.GateEvent) {
	if e.Op != r.op || e.Leave {
		return
	}
	if r.writes.Add(1) == 1 {
		return
	}
	<-r.answered
}

// Mark all read answers once the page the owner sees first is written, in one transaction; the
// rest is written after it, in groups the coordinator waits for, told as they land.
func TestMarkAllReadShowsFirstPageAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 450)
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	inbox := h.folder(model.FolderInbox)
	hold := newHoldRest(t, "enqueue")
	h.store.WatchGate(hold.watch)
	t.Cleanup(func() { h.store.WatchGate(nil) })
	var n int
	var err error
	wait.Returns(t, "mark all read, which waited for the rest", func() { n, err = c.MarkAllRead(ctx(), inbox.ID) })
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err == nil && row.IsRead {
			read++
		}
	}
	hold.answer()
	if n != len(ids) {
		t.Errorf("marked %d, want %d", n, len(ids))
	}
	if read != store.FirstPage {
		t.Errorf("%d read as it answered, want the first page, %d", read, store.FirstPage)
	}
	c.Wait()
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || !row.IsRead {
			t.Fatalf("message %d not marked read: %v", id, err)
		}
	}
	told := map[model.MessageID]bool{}
	tellings := 0
	for _, e := range r.mailEvents() {
		if e.folder == inbox.ID && len(e.changed) > 0 {
			tellings++
			for _, id := range e.changed {
				told[id] = true
			}
		}
	}
	if len(told) != len(ids) || tellings < 2 {
		t.Errorf("%d of %d messages told changed, in %d tellings", len(told), len(ids), tellings)
	}
}

// The rest of mark all read marks only the mail held as it answered: mail that came after stays
// unread.
func TestMarkAllReadLeavesMailThatCameAfter(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 3)
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	inbox := h.folder(model.FolderInbox)
	held, err := h.store.NewestMessageID(ctx())
	must(t, err)
	later, err := h.store.UpsertMessages(ctx(), inbox.ID, []model.MessageRow{{UID: 20_000, Thread: "later",
		From: model.Address{Email: "eva@example.org"}, Subject: "Later", InboxClass: model.InboxFocused,
		Date: fixedNow, MessageIDHeader: "<later@example.org>"}})
	must(t, err)
	must(t, c.markRestRead(ownersOwn(ctx()), inbox.ID, held))
	c.Wait()
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || !row.IsRead {
			t.Errorf("message %d held before was not marked read: %v", id, err)
		}
	}
	if row, err := h.store.Message(ctx(), later[0]); err != nil || row.IsRead {
		t.Errorf("the message that came after was marked read: %v", err)
	}
}

// Sorting a sender answers once the newest page of their mail is sorted, with the override; the
// rest is sorted after it, in groups the coordinator waits for, told as they land.
func TestFocusShowsFirstPageAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ids := heldMail(h, 450)
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	inbox := h.folder(model.FolderInbox)
	hold := newHoldRest(t, "set override")
	h.store.WatchGate(hold.watch)
	t.Cleanup(func() { h.store.WatchGate(nil) })
	var n int
	var err error
	wait.Returns(t, "sorting the sender, which waited for the rest", func() { n, err = c.SetFocus(ctx(), "bo@example.org", model.InboxOther) })
	if err != nil {
		t.Fatal(err)
	}
	sorted := 0
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err == nil && row.InboxClass == model.InboxOther {
			sorted++
		}
	}
	hold.answer()
	if n != len(ids) {
		t.Errorf("sorted %d, want %d", n, len(ids))
	}
	if sorted != store.FirstPage {
		t.Errorf("%d sorted as it answered, want the first page, %d", sorted, store.FirstPage)
	}
	c.Wait()
	for _, id := range ids {
		if row, err := h.store.Message(ctx(), id); err != nil || row.InboxClass != model.InboxOther {
			t.Fatalf("message %d not sorted: %v", id, err)
		}
	}
	told := map[model.MessageID]bool{}
	tellings := 0
	for _, e := range r.mailEvents() {
		if e.folder == inbox.ID && len(e.changed) > 0 {
			tellings++
			for _, id := range e.changed {
				told[id] = true
			}
		}
	}
	if len(told) != len(ids) || tellings < 2 {
		t.Errorf("%d of %d messages told changed, in %d tellings", len(told), len(ids), tellings)
	}
}

// A refresh a command starts is the background's, whatever mark the command's own change carries:
// its writes are not the owner's, and an owner's change goes before its next write.
func TestARefreshIsTheBackgrounds(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	held := heldMail(h, 50)
	// Three of the sync's writes (batch): an owner's change that waited for every write of the
	// refresh would wait for two after the one held.
	for i := range 3 * batch {
		h.imap.Deliver(mail(fmt.Sprintf("Waiting %d", i)), "INBOX")
	}
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	log := &gateLog{}
	// The refresh's first write is held in the gate while the owner's change comes.
	var started atomic.Bool
	write := newGate(t)
	h.store.WatchGate(func(e store.GateEvent) {
		log.add(e)
		if e.Op == "upsert messages" && !e.Leave && started.CompareAndSwap(false, true) {
			write.pass()
		}
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		// As a command runs it: marked the owner's.
		c.RefreshAll(model.OwnerFirst(ctx()))
	}()
	write.whenReached(t, "the refresh's write in the gate")
	log.add(store.GateEvent{Op: "the owner"})
	ops := []Op{{Actions: []model.Action{model.SetRead(held[0], true)}}}
	changed := make(chan error, 1)
	go func() {
		_, err := c.Queue().DoAll(ctx(), ops)
		changed <- err
	}()
	wait.Until(t, "the owner's change to wait for the gate", func() bool { return h.store.GateWaiters() > 0 })
	write.open()
	if err := wait.Recv(t, "the owner's change", changed); err != nil {
		t.Fatal(err)
	}
	wait.Recv(t, "the refresh", refreshed)
	seen := log.events()
	asked := -1
	for i, e := range seen {
		if e.Op == "the owner" {
			asked = i
		}
	}
	before, owners := 0, 0
	for _, e := range seen {
		if e.Op == "upsert messages" && e.First {
			t.Fatal("the refresh wrote as the owner's")
		}
	}
	for _, e := range seen[asked+1:] {
		switch {
		case e.Leave:
		case e.Op == "enqueue":
			owners++
		case owners == 0:
			before++
		}
	}
	if owners != 1 {
		t.Errorf("the owner's change took %d transactions", owners)
	}
	if before > 1 {
		t.Errorf("the owner's change waited for %d writes of the refresh, want 1 at most", before)
	}
}

// The account's turn is the guard: a sync started by a path that forgets to say it is the
// background's still writes as the background's; only a sync of what the owner's list shows
// (RefreshShown) writes as the owner's.
func TestASyncsTurnTakesTheOwnersMarkOff(t *testing.T) {
	t.Parallel()
	watched := func(t *testing.T, run func(h *harness, c *Coordinator, s *Syncer)) (writes, first int) {
		h := newHarness(t)
		s := h.synced()
		for i := range 50 {
			h.imap.Deliver(mail(fmt.Sprintf("New %d", i)), "INBOX")
		}
		c, _ := h.coordinator()
		must(t, c.AccountsChanged(ctx()))
		var mu sync.Mutex
		h.store.WatchGate(func(e store.GateEvent) {
			if e.Leave {
				return
			}
			mu.Lock()
			writes++
			if e.First {
				first++
			}
			mu.Unlock()
		})
		t.Cleanup(func() { h.store.WatchGate(nil) })
		run(h, c, s)
		h.store.WatchGate(nil)
		mu.Lock()
		defer mu.Unlock()
		return writes, first
	}
	t.Run("a path that forgets", func(t *testing.T) {
		writes, first := watched(t, func(h *harness, _ *Coordinator, s *Syncer) {
			must(t, s.SyncFolder(model.OwnerFirst(ctx()), h.folder(model.FolderInbox).ID))
		})
		if writes == 0 || first != 0 {
			t.Errorf("%d of the sync's %d writes were the owner's", first, writes)
		}
	})
	t.Run("what the list shows", func(t *testing.T) {
		writes, first := watched(t, func(h *harness, c *Coordinator, _ *Syncer) {
			c.RefreshShown(ctx(), InFolder(h.folder(model.FolderInbox).ID))
		})
		if writes == 0 || first != writes {
			t.Errorf("%d of the shown list's %d writes were the owner's", first, writes)
		}
	})
}
