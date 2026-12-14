// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
)

// handTimers are timers the test runs out by hand: each started one's wait and what it does.
type handTimers struct {
	mu      sync.Mutex
	started []handTimer
}

type handTimer struct {
	wait    time.Duration
	does    func()
	stopped *atomic.Bool
}

func (h *handTimers) start(d time.Duration, f func()) (stop func() bool) {
	stopped := &atomic.Bool{}
	h.mu.Lock()
	h.started = append(h.started, handTimer{wait: d, does: f, stopped: stopped})
	h.mu.Unlock()
	return func() bool { return !stopped.Swap(true) }
}

// next is the first timer started and not yet run out, once one is.
func (h *handTimers) next(t *testing.T) handTimer {
	t.Helper()
	var got handTimer
	wait.Until(t, "a timer to start", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for i, timer := range h.started {
			if !timer.stopped.Load() {
				got = timer
				h.started = append(h.started[:i:i], h.started[i+1:]...)
				return true
			}
		}
		return false
	})
	return got
}

// Fetching ahead a server stopped starts again by itself once the pause is over: nothing else (a
// sync, the owner opening a folder) has to come by first. A server's Retry-After is the protocol
// clients' to wait out (adapters/retry); what reaches the pass gets the shared backoff.
func TestFetchingAheadAServerPausedStartsAgainByItselfWhenThePauseEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		throttle error
		wait     time.Duration
	}{
		"JMAP":  {&SyncError{Kind: KindJMAP, Err: &jmap.HTTPError{Status: 429}}, time.Second},
		"Graph": {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindThrottled, Status: 429}}, time.Second},
		"IMAP":  {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}, time.Second},
		"lost":  {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}}, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
			var throttled atomic.Bool
			s.answer = func(model.MessageID) (int, error) {
				if throttled.CompareAndSwap(false, true) {
					return 0, tc.throttle
				}
				return 0, nil
			}
			clock := &testClock{now: fixedNow}
			timers := &handTimers{}
			c, _ := h.coordinator(clock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = timers.start; cfg.aheadJitter = jitterTop })
			h.running(c, s)
			c.prefetchSoon(h.account.ID)
			pause := timers.next(t)
			if pause.wait != tc.wait {
				t.Fatalf("paused for %v, want %v", pause.wait, tc.wait)
			}
			if h.hasBody(ids[0]) || h.hasBody(ids[1]) {
				t.Fatal("fetched ahead while the server asked to wait")
			}
			clock.add(pause.wait)
			pause.does()
			wait.Until(t, "the bodies to come", func() bool { return h.hasBody(ids[0]) && h.hasBody(ids[1]) })
		})
	}
}

// Two accounts on one server never fetch ahead at the same time: while one is at it, the other's
// turn waits, so a server several accounts share is not asked by them all at once.
func TestAccountsOnOneServerTakeTurnsFetchingAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	other := h.account
	other.ID = model.NewAccountID()
	must(t, h.store.SaveAccount(ctx(), other))
	must(t, h.secrets.Set(accounts.PasswordKey(other.ID), model.NewSecret(imapserver.Password)))
	otherSyncer := NewSyncer(Config{Account: other, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal})
	t.Cleanup(otherSyncer.Retire)
	must(t, otherSyncer.SyncFolders(ctx()))
	var inbox model.Folder
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	for _, f := range folders {
		if f.Kind == model.FolderInbox {
			inbox = f
		}
	}
	_, err = h.store.UpsertMessages(ctx(), inbox.ID, []model.MessageRow{{UID: 1, Thread: "to", From: model.Address{Email: "bo@example.org"},
		Subject: "Hej", Date: daysAgo(1), InboxClass: model.InboxFocused}})
	must(t, err)
	second := &aheadSyncer{account: other, store: h.store}

	release := make(chan struct{})
	var inside, entered atomic.Int32
	hold := func(ctx context.Context) {
		entered.Add(1)
		if inside.Add(1) > 1 {
			t.Error("both accounts fetched ahead from the server at once")
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		inside.Add(-1)
	}
	first.waits, second.waits = hold, hold
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	h.running(c, first)
	c.mu.Lock()
	c.entries[other.ID] = &entry{account: other, syncer: second}
	c.mu.Unlock()
	c.prefetchSoon(h.account.ID)
	c.prefetchSoon(other.ID)
	// One account is at it; the other either got in beside it, or waits for its turn.
	waitsItsTurn := func(id model.AccountID) bool {
		for _, w := range board.Work(id) {
			if w.Kind == activity.KindFetchAhead && w.Waiting == activity.WaitConnection {
				return true
			}
		}
		return false
	}
	wait.Until(t, "one account at it and the other in or waiting", func() bool {
		return entered.Load() == 2 || entered.Load() == 1 && (waitsItsTurn(h.account.ID) || waitsItsTurn(other.ID))
	})
	if entered.Load() == 2 {
		t.Fatal("the second account did not wait for its turn")
	}
	close(release)
	wait.Until(t, "both accounts to have fetched ahead", func() bool { return entered.Load() == 2 })
}

// An account giving way to its owner's work does so without the server's turn: another account on
// the server fetches ahead meanwhile, and the turn is taken once the account goes on.
func TestAnAccountGivingWayHoldsNoTurnOfTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.synced()
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	b := s.brokerNow()
	if b == nil {
		t.Fatal("no broker")
	}
	owner, err := b.Borrow(ctx(), RoleOwner, "")
	must(t, err)
	board := activity.New(time.Now, nil, nil)
	account := s.Account().ID
	piece := board.Start(account, activity.KindFetchAhead, h.folder(model.FolderInbox).ID)
	var taken, held atomic.Int32
	turn := func(context.Context) (func(), bool) {
		taken.Add(1)
		held.Add(1)
		return func() { held.Add(-1) }, true
	}
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(withPiece(ctx(), piece), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20, Turn: turn})
		ahead <- err
	}()
	wait.Until(t, "fetching ahead to give way", func() bool {
		for _, w := range board.Work(account) {
			if w.Kind == activity.KindFetchAhead && w.Waiting == activity.WaitConnection {
				return true
			}
		}
		return false
	})
	if held.Load() != 0 {
		t.Error("the server's turn is held while the account gives way")
	}
	owner.Return(nil)
	must(t, <-ahead)
	if taken.Load() == 0 || held.Load() != 0 {
		t.Errorf("turns taken %d, still held %d", taken.Load(), held.Load())
	}
}

// Graph throttles each mailbox apart: two Graph accounts on the one host never wait for each
// other's turn.
func TestGraphAccountsFetchAheadWithoutTakingTurns(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	syncer := func() *GraphSyncer {
		a := model.NewAccount(model.NewAccountID(), "bo@example.org", model.Endpoint{Host: "outlook.example.org"}, model.Endpoint{})
		s := NewGraphSyncer(Config{Account: a, Store: h.store, Accounts: h.accounts, Lock: h.lock}, "https://graph.example.org")
		t.Cleanup(s.Retire)
		return s
	}
	first, second := syncer(), syncer()
	end, ok := c.turnOf(first, nil)(ctx())
	if !ok {
		t.Fatal("the first account got no turn")
	}
	defer end()
	other, ok := c.turnOf(second, nil)(wait.Context(t))
	if !ok {
		t.Fatal("the second Graph account waited for the first's turn")
	}
	other()
}

// A server that stops pass after pass without saying how long to wait is waited for twice as long
// each time, seconds and never minutes, and a body that comes through starts the waits over.
func TestAServerStoppingAgainIsWaitedForLongerUpToHalfAMinute(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	unavailable := &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}
	var mu sync.Mutex
	var letThrough model.MessageID
	s.answer = func(id model.MessageID) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if id == letThrough {
			return 0, nil
		}
		return 0, unavailable
	}
	clock := &testClock{now: fixedNow}
	timers := &handTimers{}
	c, _ := h.coordinator(clock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = timers.start; cfg.aheadJitter = jitterTop })
	var waits []time.Duration
	for range 7 {
		c.prefetch(ctx(), s)
		w := timers.next(t).wait
		waits = append(waits, w)
		clock.add(w)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	if !slices.Equal(waits, want) {
		t.Fatalf("waited %v, want %v", waits, want)
	}
	mu.Lock()
	letThrough = ids[0]
	mu.Unlock()
	c.prefetch(ctx(), s)
	if w := timers.next(t).wait; w != time.Second {
		t.Errorf("after a body came through waited %v, want 1s", w)
	}
}

// jitterTop is the jitter at its top, which leaves a paused server's wait whole.
func jitterTop(n int64) int64 { return n - 1 }

// A server stopping without a Retry-After is waited for a random part of the backoff, between half
// of it and all of it, so accounts the server stopped at the same moment do not all come back at
// the same moment.
func TestAServerStoppingIsWaitedForBetweenHalfAndAllOfTheBackoff(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		jitter func(int64) int64
		want   []time.Duration
	}{
		"least": {func(int64) int64 { return 0 }, []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}},
		"most":  {jitterTop, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
			s.answer = func(model.MessageID) (int, error) {
				return 0, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}
			}
			clock := &testClock{now: fixedNow}
			timers := &handTimers{}
			c, _ := h.coordinator(clock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = timers.start; cfg.aheadJitter = tc.jitter })
			var waits []time.Duration
			for range len(tc.want) {
				c.prefetch(ctx(), s)
				w := timers.next(t).wait
				waits = append(waits, w)
				clock.add(w)
			}
			if !slices.Equal(waits, tc.want) {
				t.Fatalf("waited %v, want %v", waits, tc.want)
			}
		})
	}
}

// A server refusing the sign-in is not asked again on a timer, as signing in again and again with
// what it refused can get the account or the address blocked: fetching ahead waits for a sync that
// signs in, and goes on by itself once one does.
func TestASignInRefusedIsNotTriedAgainUntilASyncSignsIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	var refused atomic.Bool
	refused.Store(true)
	s.answer = func(model.MessageID) (int, error) {
		if refused.Load() {
			return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed}
		}
		return 0, nil
	}
	clock := &testClock{now: fixedNow}
	timers := &handTimers{}
	c, _ := h.coordinator(clock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = timers.start; cfg.aheadJitter = jitterTop })
	h.running(c, s)
	c.prefetch(ctx(), s)
	clock.add(time.Hour)
	c.prefetch(ctx(), s)
	s.mu.Lock()
	asked := len(s.asked)
	s.mu.Unlock()
	timers.mu.Lock()
	started := len(timers.started)
	timers.mu.Unlock()
	if asked != 1 || started != 0 {
		t.Fatalf("asked the server %d times and set %d timers after it refused the sign-in, want once and none", asked, started)
	}
	refused.Store(false)
	c.record(ctx(), h.account.ID, nil)
	wait.Until(t, "the body to come after a sync signed in", func() bool { return h.hasBody(ids[0]) })
}

// A pass that goes through says so in the journal once a run, paused before or not: a failure
// noted in an earlier run (the journal keeps it) is not left as the account's last word after a
// relaunch, when nothing in this run was paused.
func TestAPassThatGoesThroughIsNotedOnceARun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	c, r := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[0]) {
		t.Fatal("the body was not fetched ahead")
	}
	c.prefetch(ctx(), s)
	var ok int
	for _, n := range r.syncNotes() {
		if n == AreaFetchAhead+":" {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("noted %v, want fetching ahead noted ok once", r.syncNotes())
	}
}

// A refused sign-in noted in the journal (no pause set) gives way to an ok once a pass goes
// through after a sync signed in: the failure is not the account's last word.
func TestASignInRefusedIsNotedAndThenTheOkAfterIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	var refused atomic.Bool
	s.answer = func(model.MessageID) (int, error) {
		if refused.Load() {
			return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed}
		}
		return 0, nil
	}
	c, r := h.coordinator()
	h.running(c, s)
	c.prefetch(ctx(), s)
	later := h.hold(heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	refused.Store(true)
	c.prefetch(ctx(), s)
	refused.Store(false)
	c.record(ctx(), h.account.ID, nil)
	wait.Until(t, "the body to come after a sync signed in", func() bool { return h.hasBody(later[0]) })
	wait.Until(t, "the journal to say ok after the refusal", func() bool {
		notes := r.syncNotes()
		var ahead []string
		for _, n := range notes {
			if strings.HasPrefix(n, AreaFetchAhead+":") {
				ahead = append(ahead, n)
			}
		}
		return len(ahead) == 3 && ahead[0] == AreaFetchAhead+":" && ahead[1] != ahead[0] && ahead[2] == AreaFetchAhead+":"
	})
}
