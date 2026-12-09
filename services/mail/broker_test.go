// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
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

// However much background work holds connections, the owner gets one at once.
func TestOwnerAlwaysHasAConnection(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 3)
	var held []*Lease
	// (A search would take fetching ahead's place: TestSearchTakesFetchingAheadsConnectionAtOnce.)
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
	owner.Return(nil)
	for _, l := range held {
		l.Return(nil)
	}
}

// Two of the owner's actions at once both run while fetching ahead holds a connection.
func TestTwoOwnerActionsBothRun(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 3)
	ahead, err := borrowed(t, b, RoleAhead, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	first, err := borrowed(t, b, RoleOwner, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	second, err := borrowed(t, b, RoleQueue, "Sent")
	if err != nil {
		t.Fatalf("the second owner action waited: %v", err)
	}
	for _, l := range []*Lease{ahead, first, second} {
		l.Return(nil)
	}
}

// When every connection is in use, the one returned goes to the waiting work that comes first:
// search before sync before fetching ahead.
func TestPriorityOrderWhenFull(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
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
			l, err := b.Borrow(context.Background(), r, "INBOX")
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
}

// While an owner's lease is out, fetching ahead is told to give way at its next batch.
func TestAheadYieldsWhileOwnerDownloads(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 3)
	closed := func() bool {
		select {
		case <-b.YieldTo():
			return true
		default:
			return false
		}
	}
	if closed() {
		t.Fatal("fetching ahead gives way with nothing else running")
	}
	owner, err := borrowed(t, b, RoleOwner, "INBOX")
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
}

// A connection returned with a folder selected serves the next lease of that folder with no new
// SELECT.
func TestReuseSelectedFolder(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(mail("one"), "INBOX")
	b := brokerOn(t, s, 3)
	l, err := borrowed(t, b, RoleSync, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	l.Return(nil)
	s.ForgetServedCommands()
	again, err := borrowed(t, b, RoleAhead, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	again.Return(nil)
	for _, cmd := range s.ServedCommands() {
		if strings.Contains(strings.ToUpper(cmd), "SELECT") || strings.Contains(strings.ToUpper(cmd), "LOGIN") {
			t.Errorf("served %q for a connection already in the Inbox", cmd)
		}
	}
}

// A server that asks to wait stops fetching ahead and sync until then; the owner, the queue and
// search still borrow.
func TestThrottleStopsBackgroundOnly(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 3)
	b.Throttle(time.Now().Add(time.Hour))
	for _, r := range []Role{RoleAhead, RoleSync} {
		if _, err := borrowed(t, b, r, "INBOX"); !errors.Is(err, ErrThrottled) {
			t.Errorf("role %d borrowed while throttled: %v", r, err)
		}
	}
	for _, r := range []Role{RoleOwner, RoleQueue, RoleSearch} {
		l, err := borrowed(t, b, r, "INBOX")
		if err != nil {
			t.Errorf("role %d could not borrow while throttled: %v", r, err)
			continue
		}
		l.Return(nil)
	}
}

// Waking opens the owner's connection first, with the folder on screen selected.
func TestWakeOpensOwnerFirst(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Work", "")
	b := brokerOn(t, s, 3)
	s.ForgetServedCommands()
	b.Wake(context.Background(), "Work")
	served := s.ServedCommands()
	if i := slices.IndexFunc(served, func(c string) bool { return strings.Contains(strings.ToUpper(c), "SELECT") }); i < 0 ||
		!strings.Contains(strings.ToUpper(served[i]), "WORK") {
		t.Fatalf("served %v", served)
	}
	s.ForgetServedCommands()
	l, err := borrowed(t, b, RoleOwner, "Work")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	l.Return(nil)
	if n := len(s.ServedCommands()); n != 0 {
		t.Errorf("the owner's open after waking sent %v", s.ServedCommands())
	}
}

// A connection the server broke is not kept: the next lease opens a fresh one.
func TestABrokenLeaseIsNotKept(t *testing.T) {
	t.Parallel()
	s := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, s, 3)
	l, err := borrowed(t, b, RoleSync, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	first := l.Client()
	l.Return(&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}})
	again, err := borrowed(t, b, RoleSync, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Return(nil)
	if again.Client() == first {
		t.Error("a broken connection was lent again")
	}
}

// waiting is how many wait for a connection.
func (b *Broker) waiting() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.waiters)
}

// The account's queue runs once at a time, whichever syncer runs it: a second run waits for the
// account's turn, which only the queue, folder edits and syncs take.
func TestQueueRunsOnceAtATime(t *testing.T) {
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
	// The owner's open does not wait for the turn, which the test holds.
	opened := make(chan error, 1)
	go func() { opened <- s.FetchBody(ctx(), h.rows(model.FolderInbox)[0].ID) }()
	must(t, wait.Recv(t, "the owner's open, which waited for the account's turn", opened))
	h.lock.Release()
	must(t, <-ran)
	if len(h.pending()) != 0 {
		t.Error("the queue did not run once the turn was free")
	}
}

// YieldTo is closed while fetching ahead should give way: an owner's lease is out, or other work
// waits for a connection. Fetching ahead looks at it between batches.
func (b *Broker) YieldTo() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.yield
}
