// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// neverGiveUp keeps b's LOGOUTs waiting for the server however long it takes: a test's hold
// decides when they end, never the clock.
func neverGiveUp(b *Broker) {
	b.mu.Lock()
	b.giveUp = func(func()) func() bool { return func() bool { return true } }
	b.mu.Unlock()
}

// A connection let go counts in the budget until the server has closed it: a server that answers
// LOGOUT and only then lets the session go (RFC 3501 6.1.3) still has it signed in meanwhile, so
// the next broker opens none in its place.
func TestAConnectionLetGoCountsUntilTheServerHasClosedIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
	t.Cleanup(s.Retire)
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
	h.imap.HoldLogoutEnds()
	neverGiveUp(old)
	held[0].Return(nil)
	wait.Until(t, "the let-go connection's LOGOUT to be answered, its session kept", func() bool { return h.imap.Held() == 1 })
	if l := lentOrWaiting(t, next, RoleSync, ""); l != nil {
		l.Return(nil)
		h.imap.ReleaseLogoutEnds()
		t.Fatal("a connection was lent while the one let go was still signed in")
	}
	h.imap.ReleaseLogoutEnds()
	second, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatalf("the connection let go made no room once the server closed it: %v", err)
	}
	held[1].Return(nil)
	first.Return(nil)
	second.Return(nil)
	if peak := h.imap.PeakSignedIn(); peak > 3 {
		t.Errorf("%d connections signed in at once, budget 3", peak)
	}
}

// A connection kept unused when the account is disconnected counts in the budget until the
// server has let it go: the next broker opens none in its place meanwhile.
func TestAKeptConnectionCountsUntilItIsLoggedOutAfterADisconnect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
	t.Cleanup(s.Retire)
	old := s.brokerNow()
	kept, err := borrowed(t, old, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := borrowed(t, old, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	kept.Return(nil)
	h.imap.HoldLogouts()
	neverGiveUp(old)
	s.Disconnect()
	next := s.brokerNow()
	first, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	if l := lentOrWaiting(t, next, RoleSync, ""); l != nil {
		l.Return(nil)
		h.imap.ReleaseLogouts()
		t.Fatal("a connection was lent while the kept one was still signed in")
	}
	h.imap.ReleaseLogouts()
	second, err := borrowed(t, next, RoleSync, "")
	if err != nil {
		t.Fatalf("the kept connection made no room once logged out: %v", err)
	}
	out.Return(nil)
	first.Return(nil)
	second.Return(nil)
	if peak := h.imap.PeakSignedIn(); peak > 3 {
		t.Errorf("%d connections signed in at once, budget 3", peak)
	}
}

// The watch's connection, when the account is disconnected, ends its IDLE and is logged out, and
// counts in the budget until the server has let it go, like every other connection let go.
func TestTheWatchsConnectionCountsUntilItIsLoggedOutAfterADisconnect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox)
	watching := make(chan error, 1)
	go func() {
		_, err := s.watchOnce(wait.Context(t), inbox.ID, inbox.Path, nil)
		watching <- err
	}()
	h.idling()
	old := s.brokerNow()
	open, _, _, _ := old.counts()
	h.imap.HoldLogouts()
	neverGiveUp(old)
	s.Disconnect()
	if err := wait.Recv(t, "the watch to end", watching); err == nil {
		t.Error("the watch ended by a disconnect reported nothing")
	}
	wait.Until(t, "every connection let go, the watch's among them, to send its LOGOUT", func() bool { return h.imap.Held() == open })
	next := s.brokerNow()
	if n, _, _, _ := next.counts(); n != open {
		h.imap.ReleaseLogouts()
		t.Fatalf("the next broker counts %d connections, while %d are still signed in", n, open)
	}
	h.imap.ReleaseLogouts()
}

// Kept connections let go because one beside them turned out dead count in the budget until each
// is logged out: those still alive are signed in until then.
func TestKeptConnectionsLetGoCountUntilTheyAreLoggedOut(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Budget: Budget{Total: 3}})
	t.Cleanup(s.Retire)
	b := s.brokerNow()
	var kept []*Lease
	for range 2 {
		l, err := borrowed(t, b, RoleSync, "")
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, l)
	}
	for _, l := range kept {
		l.Return(nil)
	}
	h.imap.HoldLogouts()
	neverGiveUp(b)
	b.dropIdle()
	first, err := borrowed(t, b, RoleSync, "")
	if err != nil {
		t.Fatal(err)
	}
	if l := lentOrWaiting(t, b, RoleSync, ""); l != nil {
		l.Return(nil)
		h.imap.ReleaseLogouts()
		t.Fatal("a connection was lent while the ones let go were still signed in")
	}
	h.imap.ReleaseLogouts()
	second, err := borrowed(t, b, RoleSync, "")
	if err != nil {
		t.Fatalf("the connections let go made no room once logged out: %v", err)
	}
	first.Return(nil)
	second.Return(nil)
	if peak := h.imap.PeakSignedIn(); peak > 3 {
		t.Errorf("%d connections signed in at once, budget 3", peak)
	}
}
