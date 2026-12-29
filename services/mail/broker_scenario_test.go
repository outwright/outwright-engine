// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// brokerOn is a broker of total connections to the fake server, signed in, closed at the test's end.
func brokerOn(t *testing.T, s *imapserver.Server, total int) *Broker {
	t.Helper()
	at := lineconn.Endpoint{Host: s.Host(), Port: s.Port(), Security: lineconn.PlainLoopbackOnly}
	b := NewBroker(func(ctx context.Context) (*imap.Client, error) {
		c, err := imap.Connect(ctx, at, lineconn.Options{})
		if err != nil {
			return nil, err
		}
		if err := c.Login(ctx, imapserver.User, model.NewSecret(imapserver.Password)); err != nil {
			return nil, err
		}
		return c, nil
	}, Budget{Total: total}, time.Now)
	t.Cleanup(b.Close)
	return b
}

// counts is the broker's counters, read under its lock.
func (b *Broker) counts() (open, background, ownerOut, searchOut int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.open, b.background, b.ownerOut, b.searchOut
}

// waiting is how many wait for a connection.
func (b *Broker) waiting() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.waiters)
}

// YieldTo is closed while fetching ahead should give way: an owner's lease is out, or other work
// waits for a connection. Fetching ahead looks at it between batches.
func (b *Broker) YieldTo() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.yield
}

// TestBrokerLeases is the connections an account may open to its IMAP server: leases lent and
// returned within a budget, the owner served before the background and past the budget by one, a
// search taking fetching ahead's place at once, the lines of waiting work served in priority, a
// connection kept for the folder it has selected and let go when broken, and the budget held across
// a disconnect and a close.
func TestBrokerLeases(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	s.Deliver(mail("one"), "INBOX")

	if !t.Run("the owner gets a connection at once however much background work holds, and two of the owner's actions both run", func(t *testing.T) {
		b := brokerOn(t, s, 3)
		var held []*Lease
		// (A search would take fetching ahead's place: the next step.)
		for _, r := range []Role{RoleAhead, RoleSync, RoleWatch} {
			if l := lentOrWaiting(t, b, r, "INBOX"); l != nil {
				held = append(held, l)
			}
		}
		if len(held) != 2 {
			t.Fatalf("background work holds %d of 3 connections, want 2", len(held))
		}
		owner, err := borrowed(t, b, RoleOwner, "INBOX")
		if err != nil {
			t.Fatalf("the owner waited: %v", err)
		}
		second, err := borrowed(t, b, RoleQueue, "Sent")
		if err != nil {
			t.Fatalf("the second owner action waited: %v", err)
		}
		for _, l := range append(held, owner, second) {
			l.Return(nil)
		}
	}) {
		return
	}

	if !t.Run("with background work at its whole share two owner actions run, a search takes fetching ahead's place, and the account stays within the allowance", func(t *testing.T) {
		b := brokerOn(t, s, 4)
		var background []*Lease
		for _, r := range []Role{RoleWatch, RoleSync, RoleAhead} {
			l, err := borrowed(t, b, r, "INBOX")
			if err != nil {
				t.Fatalf("role %d: %v", r, err)
			}
			background = append(background, l)
		}
		first, err := borrowed(t, b, RoleOwner, "INBOX")
		if err != nil {
			t.Fatalf("the owner's first action waited: %v", err)
		}
		search, err := borrowed(t, b, RoleSearch, "INBOX")
		if err != nil {
			t.Fatalf("the search waited for fetching ahead: %v", err)
		}
		// Fetching ahead gives its connection back at its set's end: the account is back within
		// budget once the server has let it go (its LOGOUT answered).
		background[2].Return(nil)
		wait.Until(t, "fetching ahead to give way to the budget of 4", func() bool { open, _, _, _ := b.counts(); return open <= 4 })
		for _, l := range []*Lease{background[0], background[1], first, search} {
			l.Return(nil)
		}
		wait.Until(t, "the connections kept to come down to the budget of 4", func() bool { open, _, _, _ := b.counts(); return open <= 4 })
		if peak := s.PeakSignedIn(); peak > 4+ownerAllowance+aheadPlace {
			t.Errorf("%d connections at once, budget 4 and the allowance %d", peak, ownerAllowance+aheadPlace)
		}
		// However many of fetching ahead's leases are out, the owner opens no more than the allowance past the budget.
		c := brokerOn(t, s, 4)
		var held []*Lease
		for _, r := range []Role{RoleAhead, RoleAhead, RoleWatch} {
			l, err := borrowed(t, c, r, "INBOX")
			if err != nil {
				t.Fatalf("role %d: %v", r, err)
			}
			held = append(held, l)
		}
		for range 4 {
			if l := lentOrWaiting(t, c, RoleOwner, "INBOX"); l != nil {
				held = append(held, l)
			}
		}
		if open, _, _, _ := c.counts(); open > 4+ownerAllowance+aheadPlace {
			t.Errorf("%d connections open, budget 4 and at most %d past it", open, ownerAllowance+aheadPlace)
		}
		for _, l := range held {
			l.Return(nil)
		}
	}) {
		return
	}

	if !t.Run("a returned connection goes to the waiting work that comes first, and fetching ahead gives way while the owner is out", func(t *testing.T) {
		b := brokerOn(t, s, 2)
		holding, err := borrowed(t, b, RoleSync, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var served []Role
		var wg sync.WaitGroup
		for i, r := range []Role{RoleAhead, RoleSync, RoleSearch} {
			wg.Go(func() {
				l, err := b.Borrow(wait.Context(t), r, "INBOX")
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				served = append(served, r)
				mu.Unlock()
				l.Return(nil)
			})
			// Each waits before the next asks.
			wait.Until(t, "the borrow to stand in line", func() bool { return b.waiting() == i+1 })
		}
		holding.Return(nil)
		wg.Wait()
		if want := []Role{RoleSearch, RoleSync, RoleAhead}; !slices.Equal(served, want) {
			t.Errorf("served %v, want %v", served, want)
		}
		y := brokerOn(t, s, 3)
		closed := func() bool {
			select {
			case <-y.YieldTo():
				return true
			default:
				return false
			}
		}
		if closed() {
			t.Fatal("fetching ahead gives way with nothing else running")
		}
		owner, err := borrowed(t, y, RoleOwner, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		if !closed() {
			t.Error("fetching ahead does not give way to the owner")
		}
		owner.Return(nil)
		if closed() {
			t.Error("fetching ahead still gives way once the owner is done")
		}
	}) {
		return
	}

	if !t.Run("a connection returned with a folder selected serves the next lease of it with no new SELECT, waking opens the owner's first, a broken one is not kept", func(t *testing.T) {
		b := brokerOn(t, s, 3)
		l, err := borrowed(t, b, RoleSync, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		must(t, l.Ensure(ctx()))
		l.Return(nil)
		s.ForgetServedCommands()
		again, err := borrowed(t, b, RoleAhead, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		must(t, again.Ensure(ctx()))
		again.Return(nil)
		for _, cmd := range s.ServedCommands() {
			if strings.Contains(strings.ToUpper(cmd), "SELECT") || strings.Contains(strings.ToUpper(cmd), "LOGIN") {
				t.Errorf("served %q for a connection already in the Inbox", cmd)
			}
		}
		w := brokerOn(t, s, 3)
		s.ForgetServedCommands()
		w.Wake(ctx(), "Work")
		served := s.ServedCommands()
		if i := slices.IndexFunc(served, func(c string) bool { return strings.Contains(strings.ToUpper(c), "SELECT") }); i < 0 ||
			!strings.Contains(strings.ToUpper(served[i]), "WORK") {
			t.Fatalf("served %v", served)
		}
		s.ForgetServedCommands()
		owner, err := borrowed(t, w, RoleOwner, "Work")
		if err != nil {
			t.Fatal(err)
		}
		must(t, owner.Ensure(ctx()))
		owner.Return(nil)
		if n := len(s.ServedCommands()); n != 0 {
			t.Errorf("the owner's open after waking sent %v", s.ServedCommands())
		}
		first, err := borrowed(t, b, RoleSync, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		client := first.Client()
		first.Return(&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}})
		next, err := borrowed(t, b, RoleSync, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		defer next.Return(nil)
		if next.Client() == client {
			t.Error("a broken connection was lent again")
		}
	}) {
		return
	}

	if !t.Run("closing a broker with work waiting leaves its counts true, and a connection kept idle counts only until it is logged out", func(t *testing.T) {
		b := brokerOn(t, s, 2)
		held, err := borrowed(t, b, RoleSync, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		refused := make(chan error, 1)
		go func() {
			_, err := b.Borrow(wait.Context(t), RoleSync, "INBOX")
			refused <- err
		}()
		wait.Until(t, "the second borrow to stand in line", func() bool { return b.waiting() == 1 })
		b.Close()
		if err := wait.Recv(t, "the waiter to be turned away", refused); err == nil {
			t.Fatal("a waiter was lent a connection by a closed broker")
		}
		held.Return(nil)
		wait.Until(t, "every connection closed", func() bool { open, _, _, _ := b.counts(); return open == 0 })
		if open, background, owner, search := b.counts(); open != 0 || background != 0 || owner != 0 || search != 0 {
			t.Errorf("counts after close: open %d, background %d, owner %d, search %d; want all 0", open, background, owner, search)
		}
		// A broker made between a disconnect's letting go of the old one and that one's closing
		// counts the old one's idle connections only until they are logged out.
		prev := brokerOn(t, s, 4)
		var leased []*Lease
		for range 3 {
			l, err := borrowed(t, prev, RoleSync, "INBOX")
			if err != nil {
				t.Fatal(err)
			}
			leased = append(leased, l)
		}
		for _, l := range leased {
			l.Return(nil)
		}
		heir := brokerOn(t, s, 4)
		heir.inherit(prev)
		prev.Close()
		wait.Until(t, "the heir to count none of the old broker's idle connections once logged out", func() bool {
			open, _, _, _ := heir.counts()
			return open == 0
		})
		var taken []*Lease
		for i := range 3 {
			l, err := borrowed(t, heir, RoleSync, "INBOX")
			if err != nil {
				t.Fatalf("background connection %d of 3: %v", i+1, err)
			}
			taken = append(taken, l)
		}
		for _, l := range taken {
			l.Return(nil)
		}
	}) {
		return
	}

	t.Run("a disconnect, or a connection let go, keeps the account within its budget until the server has let the old ones go", func(t *testing.T) {
		h := newHarness(t)
		sy := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
		old := sy.brokerNow()
		var held []*Lease
		for range 2 {
			l, err := borrowed(t, old, RoleSync, "")
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, l)
		}
		sy.Disconnect()
		next := sy.brokerNow()
		first, err := borrowed(t, next, RoleSync, "")
		if err != nil {
			t.Fatal(err)
		}
		if l := lentOrWaiting(t, next, RoleSync, ""); l != nil {
			l.Return(nil)
			t.Fatal("the new broker opened past the budget while the old one's leases were out")
		}
		// A connection let go counts until the server has let it go: its LOGOUT is held meanwhile.
		h.imap.HoldLogouts()
		old.mu.Lock()
		old.giveUp = func(func()) func() bool { return func() bool { return true } }
		old.mu.Unlock()
		held[0].Return(nil)
		wait.Until(t, "the let-go connection's LOGOUT to reach the server", func() bool { return h.imap.Held() == 1 })
		if l := lentOrWaiting(t, next, RoleSync, ""); l != nil {
			l.Return(nil)
			t.Fatal("a connection was lent while the one let go was still signed in")
		}
		h.imap.ReleaseLogouts()
		second, err := borrowed(t, next, RoleSync, "")
		if err != nil {
			t.Fatalf("a lease of the old broker let go made no room: %v", err)
		}
		held[1].Return(nil)
		first.Return(nil)
		second.Return(nil)
		if peak := h.imap.PeakSignedIn(); peak > 3 {
			t.Errorf("%d connections signed in at once, budget 3", peak)
		}
		sy.Retire()
	})
}

// TestTheQueueRunsOnceAtATime: the account's queue runs once at a time, whichever syncer runs it:
// a second run waits for the account's turn, which only the queue, folder edits and syncs take, and
// the owner's open does not wait for it.
func TestTheQueueRunsOnceAtATime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	s := h.synced()
	h.enqueue(model.SetFlagged(h.rows(model.FolderInbox)[0].ID, true))
	must(t, h.lock.Acquire(ctx()))
	ran := make(chan error, 1)
	go func() { ran <- h.syncer().RunActions(ctx()) }()
	wait.Until(t, "the queue's run to stand in line for the account's turn", func() bool { return h.lock.Waiting() == 1 })
	select {
	case err := <-ran:
		t.Fatalf("the queue ran while another held the account's turn: %v", err)
	default:
	}
	opened := make(chan error, 1)
	go func() { opened <- s.FetchBody(ctx(), h.rows(model.FolderInbox)[0].ID) }()
	must(t, wait.Recv(t, "the owner's open, which waited for the account's turn", opened))
	h.lock.Release()
	must(t, wait.Recv(t, "the queue's run", ran))
	if len(h.pending()) != 0 {
		t.Error("the queue did not run once the turn was free")
	}
}
