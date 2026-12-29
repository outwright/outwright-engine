// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"fmt"
	"slices"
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

// holdRest holds back every transaction of op after the first, until the call that wrote the first
// has answered (answer): a call that waited for the rest would never answer.
type holdRest struct {
	op       string
	answered chan struct{}
	once     sync.Once
	writes   atomic.Int64
	reached  chan struct{}
}

func newHoldRest(t testing.TB, op string) *holdRest {
	r := &holdRest{op: op, answered: make(chan struct{}), reached: make(chan struct{}, 1)}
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
	select {
	case r.reached <- struct{}{}:
	default:
	}
	<-r.answered
}

// unreadIn is how many messages of the folder are unread.
func unreadIn(h *harness, folder model.FolderID) int {
	h.t.Helper()
	n, err := h.store.UnreadCountIn(ctx(), folder)
	must(h.t, err)
	return n
}

// flaggedOnServer is whether the server holds the message of uid flagged.
func flaggedOnServer(h *harness, uid uint32) bool {
	for _, m := range h.imap.Messages("INBOX") {
		if m.UID == uid {
			return slices.Contains(m.Flags, `\Flagged`)
		}
	}
	return false
}

// toldChanged is how many messages of the folder the recorder was told changed, and in how many tellings.
func toldChanged(r *recorder, folder model.FolderID) (messages, tellings int) {
	seen := map[model.MessageID]bool{}
	for _, e := range r.mailEvents() {
		if e.folder == folder && len(e.changed) > 0 {
			tellings++
			for _, id := range e.changed {
				seen[id] = true
			}
		}
	}
	return len(seen), tellings
}

// afterTheOwner counts what the gate saw after the log's own "the owner" mark: the writes of the
// background that went before the owner's change (stopping at its first transaction), and the
// owner's transactions.
func afterTheOwner(seen []store.GateEvent, background string) (before, owners int) {
	asked := -1
	for i, e := range seen {
		if e.Op == "the owner" {
			asked = i
		}
	}
	for _, e := range seen[asked+1:] {
		switch {
		case e.Leave:
		case e.Op == "enqueue":
			owners++
		case owners == 0 && e.Op == background:
			before++
		}
	}
	return before, owners
}

// TestTheOwnerGoesBeforeTheRest is the owner's own changes to many messages on a started
// coordinator over 20 mails, with the first page at 3 and a page of the rest at 7: what answers
// at once, what finishes after a pause, and what never waits for background work.
func TestTheOwnerGoesBeforeTheRest(t *testing.T) {
	h := newHarness(t, harnessOptions{store: store.OpenOptions{FirstPage: 3, BulkPage: 7}})
	h.deliverMany(20, 10)
	c, r := h.coordinator()
	h.start(c)
	h.idling()
	inbox := h.folder(model.FolderInbox)
	wait.Until(t, "20 unread held", func() bool { return unreadIn(h, inbox.ID) == 20 })
	rows := h.storedInbox()
	ids := make([]model.MessageID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}

	if !t.Run("a page of the rest and the first page are the store's, however small it is set", func(t *testing.T) {
		held, err := h.store.NewestMessageID(ctx())
		must(t, err)
		page, err := h.store.UnreadHeld(ctx(), inbox.ID, held+1, 100)
		must(t, err)
		if len(page) != 7 {
			t.Errorf("a page of the rest is %d messages, want the store's 7", len(page))
		}
		if n := h.store.FirstPageRows(); n != 3 {
			t.Errorf("the first page is %d rows, want 3", n)
		}
	}) {
		return
	}

	if !t.Run("an owner's change of many messages waits for one group of fetching ahead at most, in one transaction", func(t *testing.T) {
		log := &gateLog{}
		var arm atomic.Bool
		group := newGate(t)
		h.store.WatchGate(func(e store.GateEvent) {
			log.add(e)
			if e.Op == "set bodies" && !e.Leave && arm.CompareAndSwap(true, false) {
				group.pass()
			}
		})
		defer h.store.WatchGate(nil)
		var stop atomic.Bool
		ahead := make(chan struct{})
		go func() {
			defer close(ahead)
			for i := 0; !stop.Load(); i++ {
				_ = h.store.SetBodies(ctx(), []store.BodyWrite{{ID: ids[i%len(ids)], Raw: mail("ahead"), Facts: store.BodyFacts{IndexText: "ahead"}}})
			}
		}()
		defer func() { stop.Store(true); <-ahead }()
		wait.Until(t, "fetching ahead never wrote", func() bool { return len(log.events()) > 6 })
		arm.Store(true)
		group.whenReached(t, "a group of fetching ahead in the gate")
		ops := make([]Op, len(ids))
		for i, id := range ids {
			ops[i] = Op{Actions: []model.Action{model.SetFlagged(id, true)}}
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
		wait.Until(t, "the owner's change to wait for the gate", h.store.OwnerWaiting)
		group.open()
		d := wait.Recv(t, "the owner's change", changed)
		must(t, d.err)
		for i, o := range d.outcomes {
			if o.Err != nil {
				t.Fatalf("message %d: %v", i, o.Err)
			}
		}
		stop.Store(true)
		<-ahead
		seen := log.events()
		before, owners := afterTheOwner(seen, "set bodies")
		for _, e := range seen {
			if e.Op == "enqueue" && !e.Leave && !e.First {
				t.Error("the owner's change was not written as the owner's")
			}
		}
		if owners != 1 {
			t.Errorf("the owner's change of %d messages took %d transactions, want 1", len(ids), owners)
		}
		if before > 1 {
			t.Errorf("the owner's change waited for %d groups of fetching ahead, want 1 at most", before)
		}
		for _, id := range ids {
			if row, err := h.store.Message(ctx(), id); err != nil || !row.IsFlagged {
				t.Fatalf("message %d not flagged: %v", id, err)
			}
		}
	}) {
		return
	}

	if !t.Run("a read answers while what it opened is still being kept as opened", func(t *testing.T) {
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
		defer h.store.WatchGate(nil)
		var once sync.Once
		letGo := func() { once.Do(func() { close(release) }) }
		defer letGo()
		answered := make(chan struct{})
		go func() {
			c.MarkOpened(ctx(), ids[:3])
			close(answered)
		}()
		wait.Recv(t, "the read, which waited for its messages to be kept as opened", answered)
		letGo()
		if e := wait.Recv(t, "the messages to be kept as opened", written); !e.First {
			t.Error("kept as opened outside the owner's class")
		}
	}) {
		return
	}

	if !t.Run("mark all read answers with the first page read, a pause cuts the rest short, the resume finishes it", func(t *testing.T) {
		hold := newHoldRest(t, "enqueue")
		h.store.WatchGate(hold.watch)
		defer h.store.WatchGate(nil)
		var n int
		var err error
		wait.Returns(t, "mark all read, which waited for the rest", func() { n, err = c.MarkAllRead(ctx(), inbox.ID) })
		must(t, err)
		read := 0
		for _, id := range ids {
			if row, err := h.store.Message(ctx(), id); err == nil && row.IsRead {
				read++
			}
		}
		if n != len(ids) || read != 3 {
			t.Fatalf("marked %d of %d, %d read as it answered, want the first page, 3", n, len(ids), read)
		}
		wait.Recv(t, "the rest to begin", hold.reached)
		paused := make(chan error, 1)
		pctx := wait.Context(t)
		go func() { paused <- c.Pause(pctx) }()
		wait.Until(t, "the pause to begin", c.Paused)
		hold.answer()
		must(t, wait.Recv(t, "the pause", paused))
		if unreadIn(h, inbox.ID) == 0 {
			t.Fatal("the pause did not cut the rest short: the test proves nothing")
		}
		must(t, c.Resume(ctx()))
		wait.Until(t, "every message read after the resume, over more than one page", func() bool { return unreadIn(h, inbox.ID) == 0 })
		if messages, tellings := toldChanged(r, inbox.ID); messages < len(ids) || tellings < 2 {
			t.Errorf("%d of %d messages told changed, in %d tellings", messages, len(ids), tellings)
		}
	}) {
		return
	}

	if !t.Run("the rest of mark all read marks only the mail held as it answered", func(t *testing.T) {
		held, err := h.store.NewestMessageID(ctx())
		must(t, err)
		h.imap.Deliver(mail("came after"), "INBOX")
		wait.Until(t, "the mail that came after to be held", func() bool { return unreadIn(h, inbox.ID) == 1 })
		must(t, c.markRestRead(ownersOwn(ctx()), inbox.ID, held))
		if unreadIn(h, inbox.ID) != 1 {
			t.Errorf("the message that came after was marked read")
		}
	}) {
		return
	}

	if !t.Run("sorting a sender answers with the first page sorted, the rest after a pause", func(t *testing.T) {
		stored := h.storedInbox()
		sender := stored[0].From.Email
		hold := newHoldRest(t, "set override")
		h.store.WatchGate(hold.watch)
		defer h.store.WatchGate(nil)
		other := func() int {
			n := 0
			for _, row := range h.storedInbox() {
				if row.InboxClass == model.InboxOther {
					n++
				}
			}
			return n
		}
		var n int
		var err error
		wait.Returns(t, "sorting the sender, which waited for the rest", func() { n, err = c.SetFocus(ctx(), sender, model.InboxOther) })
		must(t, err)
		if n != len(stored) || other() != 3 {
			t.Fatalf("sorted %d of %d, %d as it answered, want the first page, 3", n, len(stored), other())
		}
		wait.Recv(t, "the rest to begin", hold.reached)
		paused := make(chan error, 1)
		pctx := wait.Context(t)
		go func() { paused <- c.Pause(pctx) }()
		wait.Until(t, "the pause to begin", c.Paused)
		hold.answer()
		must(t, wait.Recv(t, "the pause", paused))
		if other() == len(stored) {
			t.Fatal("the pause did not cut the rest short: the test proves nothing")
		}
		must(t, c.Resume(ctx()))
		wait.Until(t, "every message of the sender sorted after the resume", func() bool { return other() == len(stored) })
	}) {
		return
	}

	t.Run("a change cancelled after it is written is still cued and told, nothing begins once stopped", func(t *testing.T) {
		run, cancel := context.WithCancel(ctx())
		defer cancel()
		h.store.WatchGate(func(e store.GateEvent) {
			if e.Op == "enqueue" && e.Leave {
				cancel()
			}
		})
		var mu sync.Mutex
		cued, tellings := 0, 0
		q := &Queue{Store: h.store,
			Changed: func(model.AccountID) { mu.Lock(); cued++; mu.Unlock() },
			Mail:    func(model.AccountID, Change) { mu.Lock(); tellings++; mu.Unlock() }}
		ops := []Op{{Actions: []model.Action{model.SetFlagged(ids[0], false)}}}
		if _, err := q.DoAll(run, ops); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if cued == 0 || tellings == 0 {
			t.Errorf("cued %d times, told %d times: want both", cued, tellings)
		}
		mu.Unlock()
		h.store.WatchGate(nil)
		var wrote atomic.Int64
		h.store.WatchGate(func(e store.GateEvent) {
			if e.Op == "mark opened" || e.Op == "owe rest" || e.Op == "enqueue" || e.Op == "set override" {
				wrote.Add(1)
			}
		})
		defer h.store.WatchGate(nil)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() { c.MarkOpened(ctx(), ids[:3]) })
		}
		c.Stop()
		wg.Wait()
		wrote.Store(0)
		c.MarkOpened(ctx(), ids[:3])
		c.payRest(ctx(), store.Rest{Kind: store.RestRead, Folder: inbox.ID, Held: ids[0]})
		c.Wait()
		if n := wrote.Load(); n != 0 {
			t.Errorf("%d writes after the coordinator stopped", n)
		}
	})
}

// TestTheBackgroundGivesWayToTheOwner is what the account's turn and the write gate do for the
// owner while a sync or a refresh works, on a syncer whose batch is 3 and whose pieces are 2.
func TestTheBackgroundGivesWayToTheOwner(t *testing.T) {
	h := newHarness(t)
	held := heldMail(h, 5)
	const batchRows, pieceRows = 3, 2
	syncer := func() *Syncer {
		s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
			Now: func() time.Time { return fixedNow }, Journal: h.journal, batch: batchRows, batchPiece: pieceRows})
		h.t.Cleanup(s.Retire)
		return s
	}

	if !t.Run("a queued change goes before the background's work that waits for the turn", func(t *testing.T) {
		h.imap.Deliver(mail("One"), "INBOX")
		s := syncer()
		must(t, s.SyncFolders(ctx()))
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
		var row model.MessageRow
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "One" {
				row = r
			}
		}
		holding, release := newGate(t), newGate(t)
		go func() {
			_ = s.exclusive(ctx(), func(context.Context) error {
				holding.pass()
				release.pass()
				return nil
			})
		}()
		holding.whenReached(t, "the turn to be held")
		holding.open()
		background := make(chan bool, 1)
		go func() {
			_ = s.exclusive(ctx(), func(context.Context) error {
				background <- flaggedOnServer(h, row.UID)
				return nil
			})
		}()
		wait.Until(t, "the background's work to stand in line for the turn", func() bool { return s.lock.Waiting() == 1 })
		h.enqueue(model.SetFlagged(row.ID, true))
		done := make(chan error, 1)
		go func() { done <- s.RunActions(ctx()) }()
		wait.Until(t, "the queued change to wait for the turn as the owner's", s.lock.OwnerWaiting)
		release.open()
		must(t, wait.Recv(t, "the queued change", done))
		if !wait.Recv(t, "the background's work", background) {
			t.Error("the background's work went before the queued change")
		}
	}) {
		return
	}

	if !t.Run("a sync holding the turn for a batch hands it to a queued change at its next pause", func(t *testing.T) {
		before := len(h.rows(model.FolderInbox))
		total := batchRows*2 + 1
		for i := range total {
			h.imap.Deliver(mail(fmt.Sprintf("m%03d", i)), "INBOX")
		}
		var flagged model.MessageRow
		for _, r := range h.rows(model.FolderInbox) {
			flagged = r
			break
		}
		s := syncer()
		h.imap.ForgetServedCommands()
		h.imap.HoldSelects("INBOX")
		defer h.imap.ReleaseSelects()
		synced := make(chan error, 1)
		go func() { synced <- s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID) }()
		wait.Until(t, "the sync to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
		h.enqueue(model.SetFlagged(flagged.ID, true))
		ran := make(chan error, 1)
		go func() { ran <- s.RunActions(ctx()) }()
		wait.Until(t, "the queued change to wait for the turn as the owner's", s.lock.OwnerWaiting)
		h.imap.ReleaseSelects()
		must(t, wait.Recv(t, "the queued change", ran))
		if !flaggedOnServer(h, flagged.UID) {
			t.Fatal("the change did not reach the server")
		}
		if got := len(h.rows(model.FolderInbox)) - before; got >= batchRows {
			t.Errorf("the queued change waited for the sync's whole batch (%d brought in)", got)
		}
		must(t, wait.Recv(t, "the sync", synced))
		if n := len(h.rows(model.FolderInbox)) - before; n != total {
			t.Errorf("%d brought in after the sync, want %d", n, total)
		}
	}) {
		return
	}

	if !t.Run("a refresh is the background's, an owner's change goes before its next write", func(t *testing.T) {
		for i := range 3 * batchRows {
			h.imap.Deliver(mail(fmt.Sprintf("Waiting %d", i)), "INBOX")
		}
		c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.batch, cfg.batchPiece = batchRows, pieceRows })
		must(t, c.AccountsChanged(ctx()))
		log := &gateLog{}
		var started atomic.Bool
		write := newGate(t)
		h.store.WatchGate(func(e store.GateEvent) {
			log.add(e)
			if e.Op == "upsert messages" && !e.Leave && started.CompareAndSwap(false, true) {
				write.pass()
			}
		})
		defer h.store.WatchGate(nil)
		refreshed := make(chan struct{})
		go func() {
			defer close(refreshed)
			c.RefreshAll(model.OwnerFirst(ctx()))
		}()
		write.whenReached(t, "the refresh's write in the gate")
		log.add(store.GateEvent{Op: "the owner"})
		changed := make(chan error, 1)
		go func() {
			_, err := c.Queue().DoAll(ctx(), []Op{{Actions: []model.Action{model.SetRead(held[0], true)}}})
			changed <- err
		}()
		wait.Until(t, "the owner's change to wait for the gate", h.store.OwnerWaiting)
		write.open()
		must(t, wait.Recv(t, "the owner's change", changed))
		wait.Recv(t, "the refresh", refreshed)
		seen := log.events()
		for _, e := range seen {
			if e.Op == "upsert messages" && e.First {
				t.Fatal("the refresh wrote as the owner's")
			}
		}
		before, owners := afterTheOwner(seen, "upsert messages")
		if owners != 1 || before > 1 {
			t.Errorf("the owner's change took %d transactions after %d writes of the refresh, want 1 after at most 1", owners, before)
		}
	}) {
		return
	}

	t.Run("only a sync of what the list shows writes as the owner's", func(t *testing.T) {
		watched := func(run func(c *Coordinator, s *Syncer)) (writes, first int) {
			for i := range 5 {
				h.imap.Deliver(mail(fmt.Sprintf("New %d", i)), "INBOX")
			}
			s := syncer()
			must(t, s.SyncFolders(ctx()))
			c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.batch, cfg.batchPiece = batchRows, pieceRows })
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
			run(c, s)
			h.store.WatchGate(nil)
			mu.Lock()
			defer mu.Unlock()
			return writes, first
		}
		writes, first := watched(func(_ *Coordinator, s *Syncer) {
			must(t, s.SyncFolder(model.OwnerFirst(ctx()), h.folder(model.FolderInbox).ID))
		})
		if writes == 0 || first != 0 {
			t.Errorf("a path that forgets: %d of the sync's %d writes were the owner's", first, writes)
		}
		writes, first = watched(func(c *Coordinator, _ *Syncer) {
			c.RefreshShown(ctx(), InFolder(h.folder(model.FolderInbox).ID))
		})
		if writes == 0 || first != writes {
			t.Errorf("the shown list: %d of its %d writes were the owner's", first, writes)
		}
	})
}

// TestTheRestIsToldOncePerPage is mark all read over 40 mails with the first page at 3 and the
// rest in one page larger than a group: the lists are told of the page once, not of each group of
// it, so an app reads the conversations it names once rather than once a group.
func TestTheRestIsToldOncePerPage(t *testing.T) {
	h := newHarness(t, harnessOptions{store: store.OpenOptions{FirstPage: 3, BulkPage: 40}})
	h.deliverMany(40, 10)
	c, r := h.coordinator()
	h.start(c)
	h.idling()
	inbox := h.folder(model.FolderInbox)
	wait.Until(t, "40 unread held", func() bool { return unreadIn(h, inbox.ID) == 40 })
	_, before := toldChanged(r, inbox.ID)
	n, err := c.MarkAllRead(ctx(), inbox.ID)
	must(t, err)
	if n != 40 {
		t.Fatalf("marked %d, want 40", n)
	}
	wait.Until(t, "every message read and told", func() bool {
		messages, _ := toldChanged(r, inbox.ID)
		return unreadIn(h, inbox.ID) == 0 && messages >= 40
	})
	_, tellings := toldChanged(r, inbox.ID)
	// The first page told once, the rest's one page once.
	if tellings-before != 2 {
		t.Errorf("mark all read told the list %d times, want 2: the first page and the rest's one page", tellings-before)
	}
}
