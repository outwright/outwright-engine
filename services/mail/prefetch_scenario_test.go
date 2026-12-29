// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"database/sql"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
)

// TestFetchingAheadOverIMAP is a mailbox whose bodies are fetched ahead from a real IMAP fake: in few
// sets after one SELECT, sets sized by the network and not by the writes waiting for a turn, a cut
// connection keeping what came, the owner's open going first, the store failing, and what is told.
func TestFetchingAheadOverIMAP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(30, 10_000)
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	idsOf := func() []model.MessageID {
		var ids []model.MessageID
		for _, r := range h.rows(model.FolderInbox) {
			ids = append(ids, r.ID)
		}
		return ids
	}

	// 1. Sets are sized by the time the bodies took on the network: on 100 KB/s a set after the first
	// carries about a second or two of it, however long its writes wait for the account's turn.
	const size, rate = 10_000, 100_000
	clock := &networkClock{imap: h.imap, rate: rate}
	s.aheadNow = clock.now
	done := make(chan struct{})
	held := make(chan struct{})
	go func() {
		defer close(held)
		for {
			if h.lock.Acquire(ctx()) != nil {
				return
			}
			waiting := false
			wait.Until(t, "a write to wait for the account's turn, or the fetch to end", func() bool {
				select {
				case <-done:
					return true
				default:
				}
				waiting = h.lock.Waiting() > 0
				return waiting
			})
			if waiting {
				clock.waited.Add(int64(400 * time.Millisecond))
			}
			h.lock.Release()
			if !waiting {
				return
			}
		}
	}()
	h.imap.ForgetServedCommands()
	_, err := s.FetchAhead(ctx(), inbox, idsOf(), aheadAsk{Limit: 1 << 20})
	close(done)
	wait.Recv(t, "the turn's holder to end", held)
	must(t, err)
	if clock.waited.Load() == 0 {
		t.Fatal("no write waited for the account's turn")
	}
	sets := bodySets(h.imap.ServedCommands())
	if len(sets) < 3 || h.heldCount(inbox) != 30 {
		t.Fatalf("%d sets, %d held: %v", len(sets), h.heldCount(inbox), sets)
	}
	for _, set := range sets[1 : len(sets)-1] {
		if bytes := len(set) * size; bytes < rate*8/10 || bytes > rate*22/10 {
			t.Errorf("a set of %d bytes at %d a second: %v", bytes, rate, sets)
		}
	}
	if n := countServed(h.imap.ServedCommands(), " SELECT "); n != 1 {
		t.Errorf("%d SELECTs for the whole pass", n)
	}
	s.aheadNow = time.Now

	// 2. A connection cut after 3 bodies of 5 keeps the 3; the next run asks for the other 2 alone.
	for i := range 5 {
		h.imap.Deliver(msg{subject: "late " + string(rune('a'+i)), date: daysAgo(0.01), body: "y"}.bytes(), "INBOX")
	}
	must(t, s.SyncFolder(ctx(), inbox))
	var late []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if !r.HasBody {
			late = append(late, r.ID)
		}
	}
	h.imap.DropFetchAfter(3)
	if _, err := s.FetchAhead(ctx(), inbox, late, aheadAsk{Limit: 1 << 20}); err == nil {
		t.Fatal("a cut connection went unnoticed")
	}
	if n := h.heldCount(inbox); n != 33 {
		t.Fatalf("held %d after the cut, want the 3 that came and the 30 before", n)
	}
	h.imap.ForgetServedCommands()
	_, err = s.FetchAhead(ctx(), inbox, late, aheadAsk{Limit: 1 << 20})
	must(t, err)
	var asked []uint32
	for _, set := range bodySets(h.imap.ServedCommands()) {
		asked = append(asked, set...)
	}
	if n := h.heldCount(inbox); n != 35 || len(asked) != 2 {
		t.Errorf("held %d, the next run asked for %v, want the 2 left", n, asked)
	}

	// 3. An open during fetching ahead runs while the set under way ends; the next set waits for it,
	// and the pass is told as waiting for a connection.
	for i := range 8 {
		h.imap.Deliver(msg{subject: "open " + string(rune('a'+i)), date: daysAgo(0.001), body: "z"}.bytes(), "INBOX")
	}
	must(t, s.SyncFolder(ctx(), inbox))
	var pending []model.MessageRow
	for _, r := range h.rows(model.FolderInbox) {
		if !r.HasBody {
			pending = append(pending, r)
		}
	}
	slices.SortFunc(pending, func(a, b model.MessageRow) int { return int(a.UID) - int(b.UID) })
	opened := pending[len(pending)-1]
	var rest []model.MessageID
	for _, r := range pending[:len(pending)-1] {
		rest = append(rest, r.ID)
	}
	s.mu.Lock()
	s.aheadRate = 1 // one message a set
	s.mu.Unlock()
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	defer h.imap.ReleaseBodies()
	board := activity.New(time.Now, nil, nil)
	piece := board.Start(s.Account().ID, activity.KindFetchAhead, inbox)
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(withPiece(ctx(), piece), inbox, rest, aheadAsk{Limit: 1 << 20})
		ahead <- err
	}()
	wait.Until(t, "fetching ahead to start", func() bool { return len(bodySets(h.imap.ServedCommands())) > 0 })
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	open := make(chan error, 1)
	go func() { _, err := s.TakeBody(ctx(), opened.ID); open <- err }()
	wait.Until(t, "the open to reach the server", func() bool { return countServed(h.imap.ServedCommands(), " SELECT ") > 0 })
	before := len(bodySets(h.imap.ServedCommands()))
	h.imap.ReleaseBodies()
	wait.Until(t, "fetching ahead to give way to the open", func() bool {
		w, ok := workOf(board, s.Account().ID, activity.KindFetchAhead)
		return ok && w.Waiting == activity.WaitConnection
	})
	if during := len(bodySets(h.imap.ServedCommands())) - before; during > 1 {
		t.Errorf("%d sets fetched ahead while the open ran, want the one under way at most", during)
	}
	h.imap.ReleaseSelects()
	must(t, wait.Recv(t, "the open", open))
	must(t, wait.Recv(t, "the pass", ahead))
	if n := h.heldCount(inbox); n != 43 {
		t.Errorf("held %d of 43", n)
	}

	// 4. The store failing stops the pass at the set whose write failed, each of it told.
	for i := range 6 {
		h.imap.Deliver(msg{subject: "fail " + string(rune('a'+i)), date: daysAgo(0.0001), body: "w"}.bytes(), "INBOX")
	}
	must(t, s.SyncFolder(ctx(), inbox))
	var failing []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if !r.HasBody {
			failing = append(failing, r.ID)
		}
	}
	db, err := sql.Open("sqlite", h.path)
	must(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx(), `CREATE TRIGGER refuse BEFORE UPDATE OF body ON message BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	must(t, err)
	told := map[model.MessageID]error{}
	h.imap.ForgetServedCommands()
	if _, err := s.FetchAhead(ctx(), inbox, failing, aheadAsk{Limit: 1 << 20, Each: func(id model.MessageID, _ kept, err error) bool {
		told[id] = err
		return true
	}}); err == nil {
		t.Error("the pass went on after the store failed")
	}
	if got := bodySets(h.imap.ServedCommands()); len(got) != 1 {
		t.Errorf("%d sets fetched, want the one whose write failed: %v", len(got), got)
	}
	for _, id := range failing[:1] {
		if told[id] == nil {
			t.Errorf("message %d fetched, not kept, and not told so", id)
		}
	}
	_, err = db.ExecContext(ctx(), `DROP TRIGGER refuse`)
	must(t, err)

	// 5. What fetching ahead changes is told as ahead, never as mail; twins in another folder follow
	// the body that made their paperclip known.
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	row := h.rows(model.FolderInbox)[0]
	c.mailChanged(h.account.ID, Change{Folder: row.Folder, Changed: []model.MessageID{row.ID}, Ahead: true})
	if got := r.aheadTold(); !slices.Contains(got, row.ID) || slices.Contains(r.changed(row.Folder), row.ID) {
		t.Errorf("told ahead %v, as mail %v", got, r.changed(row.Folder))
	}
}

// TestAPassOfFetchingAhead is what a pass does as the server answers it: which errors stop it and
// which refuse one message alone, unfit mail pausing the account and its notes, a paused server
// started again by its own timer, and the owner's switches.
func TestAPassOfFetchingAhead(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err   error
		stops bool
	}{
		"gone":        {&SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone}, false},
		"no":          {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "could not be FETCHed"}}, false},
		"limit":       {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "LIMIT"}}, true},
		"unavailable": {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}, true},
		"net":         {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}}, true},
		"sign-in":     {&SyncError{Kind: KindNeedsSignIn}, true},
		"graph 404":   {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNotFound}}, false},
		"graph 429":   {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindThrottled, Status: 429}}, true},
		"not on":      {ErrNotOnServer, false},
		"store":       {&SyncError{Kind: KindStore, Err: errors.New("disk")}, true},
	} {
		if got := stopsPass(c.err); got != c.stops {
			t.Errorf("%s: stops %v, want %v", name, got, c.stops)
		}
	}

	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range 5 {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i + 1)})
	}
	ids := h.hold(rows...)
	clock := &testClock{now: fixedNow}
	timers := &handTimers{}
	c, r := h.coordinator(clock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = timers.start; cfg.aheadJitter = jitterTop })

	// Mail that does not fit in a row pauses the account and is noted; the pause is waited out.
	s.answer = func(model.MessageID) (int, error) { return 0, errUnfitAhead }
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[:refusalsInARow]) {
		t.Fatalf("asked %v", got)
	}
	if !slices.Contains(r.syncNotes(), AreaFetchAhead+":"+CodeUnfitAhead) {
		t.Errorf("notes %v", r.syncNotes())
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Errorf("asked again at once: %v", got)
	}

	// A server that asks to wait is waited for, then fetching ahead starts again by itself.
	for name, tc := range map[string]struct {
		throttle error
		wait     time.Duration
	}{
		"JMAP":  {&SyncError{Kind: KindJMAP, Err: &jmap.HTTPError{Status: 429}}, time.Second},
		"Graph": {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindThrottled, Status: 429}}, time.Second},
		"IMAP":  {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}, time.Second},
	} {
		k := newHarness(t)
		ks := k.ahead()
		held := k.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
		var throttled atomic.Bool
		ks.answer = func(model.MessageID) (int, error) {
			if throttled.CompareAndSwap(false, true) {
				return 0, tc.throttle
			}
			return 0, nil
		}
		kclock := &testClock{now: fixedNow}
		ktimers := &handTimers{}
		kc, _ := k.coordinator(kclock.shape, func(cfg *CoordinatorConfig) { cfg.aheadTimer = ktimers.start; cfg.aheadJitter = jitterTop })
		k.running(kc, ks)
		kc.prefetchSoon(k.account.ID)
		pause := ktimers.next(t)
		if pause.wait != tc.wait || k.hasBody(held[0]) || k.hasBody(held[1]) {
			t.Fatalf("%s: paused for %v, want %v", name, pause.wait, tc.wait)
		}
		kclock.add(pause.wait)
		pause.does()
		wait.Until(t, name+": the bodies to come after the pause", func() bool { return k.hasBody(held[0]) && k.hasBody(held[1]) })
	}
}
