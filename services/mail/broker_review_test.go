// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// counts is the broker's counters, read under its lock.
func (b *Broker) counts() (open, background, ownerOut, searchOut int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.open, b.background, b.ownerOut, b.searchOut
}

// With background work holding its whole share (watching, a sync, fetching ahead), two of the
// owner's actions both run at once, and once fetching ahead gives its connection back the account
// is within its budget again.
func TestTwoOwnerActionsDoNotWaitBehindBackgroundAtItsShare(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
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
	second, err := borrowed(t, b, RoleQueue, "INBOX")
	if err != nil {
		t.Fatalf("the owner's second action waited behind background work: %v", err)
	}
	// Fetching ahead gives its connection back at its set's end: the account is back within budget
	// once the server has let it go (its LOGOUT answered).
	background[2].Return(nil)
	wait.Until(t, "fetching ahead to give way to the budget of 4", func() bool { open, _, _, _ := b.counts(); return open <= 4 })
	for _, l := range append(background[:2], first, second) {
		l.Return(nil)
	}
	wait.Until(t, "the connections kept to come down to the budget of 4", func() bool { open, _, _, _ := b.counts(); return open <= 4 })
	if peak := s.PeakSignedIn(); peak > 4+ownerAllowance {
		t.Errorf("%d connections at once, budget 4 and the owner's allowance %d", peak, ownerAllowance)
	}
}

// A search takes fetching ahead's place at once: while background work holds its share with
// fetching ahead among it, the search's lease comes without waiting for the set to end.
func TestSearchTakesFetchingAheadsConnectionAtOnce(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 4)
	var held []*Lease
	for _, r := range []Role{RoleWatch, RoleSync, RoleAhead, RoleOwner} {
		l, err := borrowed(t, b, r, "INBOX")
		if err != nil {
			t.Fatalf("role %d: %v", r, err)
		}
		held = append(held, l)
	}
	search, err := borrowed(t, b, RoleSearch, "INBOX")
	if err != nil {
		t.Fatalf("the search waited for fetching ahead: %v", err)
	}
	held[2].Return(nil)
	wait.Until(t, "fetching ahead to give way to the budget of 4", func() bool { open, _, _, _ := b.counts(); return open <= 4 })
	search.Return(nil)
	for _, l := range []*Lease{held[0], held[1], held[3]} {
		l.Return(nil)
	}
}

// Closing a broker with work waiting leaves its counters true: nothing below zero once every lease
// is back.
func TestClosingABrokerKeepsItsCountsTrue(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 2)
	held, err := borrowed(t, b, RoleSync, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	refused := make(chan error, 1)
	go func() {
		_, err := b.Borrow(context.Background(), RoleSync, "INBOX")
		refused <- err
	}()
	wait.Until(t, "the second borrow to stand in line", func() bool { return b.waiting() == 1 })
	b.Close()
	if err := <-refused; err == nil {
		t.Fatal("a waiter was lent a connection by a closed broker")
	}
	held.Return(nil)
	// The lease's connection counts until its LOGOUT is answered.
	wait.Until(t, "every connection closed", func() bool { open, _, _, _ := b.counts(); return open == 0 })
	if open, background, owner, search := b.counts(); open != 0 || background != 0 || owner != 0 || search != 0 {
		t.Errorf("counts after close: open %d, background %d, owner %d, search %d; want all 0", open, background, owner, search)
	}
}

// A disconnect while leases are out does not let the next broker open a full budget beside them:
// the account's connections stay within the budget.
func TestADisconnectKeepsTheAccountWithinItsBudget(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
	old := s.brokerNow()
	var held []*Lease
	for range 2 {
		l, err := borrowed(t, old, RoleSync, "")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, l)
	}
	s.Disconnect()
	next := s.brokerNow()
	first, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	if l := lentOrWaiting(t, next, RoleSync, ""); l != nil {
		l.Return(nil)
		t.Fatal("the new broker opened past the budget while the old one's leases were out")
	}
	held[0].Return(nil)
	second, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatalf("a lease of the old broker returned made no room: %v", err)
	}
	held[1].Return(nil)
	first.Return(nil)
	second.Return(nil)
	if peak := h.imap.PeakSignedIn(); peak > 3 {
		t.Errorf("%d connections at once, budget 3", peak)
	}
	s.Retire()
}

// A connection let go counts in the budget until the server has let it go: a server slow to answer
// LOGOUT still has it signed in, so the next broker opens none in its place meanwhile.
func TestAConnectionLetGoCountsUntilItsLogoutIsAnswered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
	old := s.brokerNow()
	var held []*Lease
	for range 2 {
		l, err := borrowed(t, old, RoleSync, "")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, l)
	}
	s.Disconnect()
	next := s.brokerNow()
	first, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	// The let-go connection's LOGOUT is held at the server, never given up on meanwhile.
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
	s.Retire()
}

// However many of fetching ahead's leases are out, the owner's actions open no more than the
// ceiling past the budget: fetching ahead's place counts once.
func TestTheOwnerTakesFetchingAheadsPlaceOnce(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 4)
	var held []*Lease
	for _, r := range []Role{RoleAhead, RoleAhead, RoleWatch} {
		l, err := borrowed(t, b, r, "INBOX")
		if err != nil {
			t.Fatalf("role %d: %v", r, err)
		}
		held = append(held, l)
	}
	for range 4 {
		if l := lentOrWaiting(t, b, RoleOwner, "INBOX"); l != nil {
			held = append(held, l)
		}
	}
	if open, _, _, _ := b.counts(); open > 4+ceiling {
		t.Errorf("%d connections open, budget 4 and at most %d past it", open, ceiling)
	}
	for _, l := range held {
		l.Return(nil)
	}
}
