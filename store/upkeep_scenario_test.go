// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// readsOf is what the store tells of the bodies: the raw messages, headers, what is held, what a
// search finds, what is left to fetch and what may be dropped.
func readsOf(t *testing.T, f *fixture, held []model.MessageID) string {
	t.Helper()
	var b strings.Builder
	for _, id := range held {
		raw, err := f.s.Body(ctx, id)
		f.must(err)
		header, err := f.s.Header(ctx, id)
		f.must(err)
		m, _ := f.message(id)
		fmt.Fprintf(&b, "%d %q %q %v\n", id, raw, header, m.HasBody)
	}
	for i := range 6 {
		fmt.Fprintf(&b, "%v ", ids(f.search(fmt.Sprintf("kangaroo%d", i))))
	}
	since, now := minutes(0), minutes(1000)
	fetch, err := f.s.BodiesToFetch(ctx, f.account.ID, since, now, 100, nil, 100)
	f.must(err)
	size, err := f.s.BodyBytes(ctx)
	f.must(err)
	spared, err := f.s.SparedBytes(ctx, minutes(400))
	f.must(err)
	rule := DropRule{Before: minutes(1000), Now: now, Accounts: []model.AccountID{f.account.ID}, Spared: minutes(400)}
	can, err := f.s.CanDrop(ctx, rule)
	f.must(err)
	fmt.Fprintln(&b, fetch, size, spared, can)
	return b.String()
}

// moveSome runs n groups of the body move (all of it when n < 0): whether it is done.
func moveSome(t *testing.T, s *Store, n int) bool {
	t.Helper()
	for i := 0; n < 0 || i < n; i++ {
		done, err := s.moveStep(ctx)
		mustOK(t, err)
		if done {
			return true
		}
	}
	return false
}

// A store with bodies in rows and out of them is kept in order by the upkeep, in groups the owner's
// writes go between.
func TestUpkeepOverABodyStore(t *testing.T) {
	f, ids := compactFixture(t)
	smallFillGroups(f.s, 3)
	// Only the bytes of a group bound it: no clock decides where a group ends.
	f.s.moveSlice, f.s.compactSlice = time.Hour, time.Hour
	f.s.moveBytes = 1 << 10
	asBeforeTheMove(t, f.s)
	var total int
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM message`).Scan(&total))

	var written string
	if !t.Run("body state before the move is read from the row itself", func(t *testing.T) {
		written = readsOf(t, f, ids)
		if !strings.Contains(written, "kangaroo") && !strings.Contains(written, "body 3") {
			t.Fatalf("the fixture holds no body: %s", written)
		}
	}) {
		return
	}

	if !t.Run("the move goes in groups bounded by bytes, and reads the same all through", func(t *testing.T) {
		before := rowsHoldingBodies(t, f.s)
		groups := 0
		for {
			done, err := f.s.moveStep(ctx)
			f.must(err)
			groups++
			if got := readsOf(t, f, ids); got != written {
				t.Fatalf("after group %d:\n%s\nwas:\n%s", groups, got, written)
			}
			if done {
				break
			}
			if groups > 100 {
				t.Fatal("the move never ended")
			}
		}
		if groups < 3 || groups > before {
			t.Fatalf("%d rows moved in %d groups: a group's bytes did not bound it", before, groups)
		}
		if n := rowsHoldingBodies(t, f.s); n != 0 {
			t.Fatalf("%d rows still hold their bodies", n)
		}
	}) {
		return
	}

	if !t.Run("the move stops and resumes, a body written meanwhile stays, a sealed draft stays sealed", func(t *testing.T) {
		asBeforeTheMove(t, f.s)
		if moveSome(t, f.s, 1) {
			t.Fatal("the move ended in one group")
		}
		mid := rowsHoldingBodies(t, f.s)
		raw := []byte("From: bo@example.org\r\n\r\nwritten during the move\r\n")
		f.must(f.s.SetBody(ctx, ids[2], raw, BodyFacts{}))
		f.must(f.s.SetBody(ctx, ids[0], raw, BodyFacts{}))
		f.must(f.s.Close())
		f.s = open(f.t, f.path)
		f.s.moveSlice, f.s.moveBytes = time.Hour, 1<<10
		moveSome(t, f.s, -1)
		for _, id := range []model.MessageID{ids[0], ids[2]} {
			if got, err := f.s.Body(ctx, id); err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("body of %d: %q %v", id, got, err)
			}
		}
		if n := rowsHoldingBodies(t, f.s); n != 0 || mid == 0 {
			t.Fatalf("%d rows hold their bodies after the move, %d midway", n, mid)
		}

		f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
		text := []byte("Subject: Zebrafinch plans\r\n\r\nThe quokka meeting is moved.\r\n")
		row := model.MessageRow{Thread: "d1", Subject: "Zebrafinch plans", Preview: "The quokka meeting",
			InboxClass: model.InboxFocused, Header: []byte("Subject: ...\r\n")}
		draft, err := f.keep(Draft{Row: row, Body: text, Facts: BodyFacts{Read: true, IndexText: "The quokka meeting",
			Preview: "The quokka meeting", RefreshPreview: true}, Protection: encrypting(), Then: model.ActionSaveDraft})
		f.must(err)
		asBeforeTheMove(t, f.s)
		moveSome(t, f.s, -1)
		got := f.stored(draft)
		if got.sealedBody == nil || len(got.body) != 0 || f.indexHolds("quokka") || f.fileHolds("quokka") {
			t.Fatalf("a sealed draft moved held plain: %+v", got)
		}
		if body, err := f.s.Body(ctx, draft); err != nil || !bytes.Equal(body, text) {
			t.Fatalf("the sealed draft reads %q %v", body, err)
		}

		// A plain draft to be encrypted, moved before the store had a sealer, is sealed whole after.
		plain, err := f.keep(Draft{Row: model.MessageRow{Thread: "d2", Subject: "Quokka", InboxClass: model.InboxFocused},
			Body: []byte("Subject: Quokka\r\n\r\nThe numbat text"), Facts: BodyFacts{Read: true, IndexText: "The numbat text"},
			Protection: encrypting(), Then: model.ActionSaveDraft})
		f.must(err)
		asBeforeTheMove(t, f.s)
		moveSome(t, f.s, -1)
		for n := 1; n > 0; {
			n, err = f.s.SealHeld(ctx, 10)
			f.must(err)
		}
		if p := f.stored(plain); p.sealedBody == nil || len(p.body) != 0 || f.fileHolds("numbat") {
			t.Fatalf("a plain draft moved is not sealed whole: %+v", p)
		}
	}) {
		return
	}

	if !t.Run("the compaction goes in groups and keeps every row, child row, index and search entry", func(t *testing.T) {
		_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillCompact)
		f.must(err)
		before := dump(t, f.s)
		f.s.compactSlice = 0
		if groups := compactToTheEnd(t, f.s); groups < 2 {
			t.Fatalf("compacted in %d group", groups)
		}
		if after := dump(t, f.s); after != before {
			was, now := strings.Split(before, "\n"), strings.Split(after, "\n")
			var gone, came []string
			for _, l := range was {
				if !slices.Contains(now, l) {
					gone = append(gone, l)
				}
			}
			for _, l := range now {
				if !slices.Contains(was, l) {
					came = append(came, l)
				}
			}
			t.Fatalf("changed by the compaction: gone %q, came %q", gone, came)
		}
		var ok string
		f.must(f.s.db.QueryRow(`PRAGMA integrity_check`).Scan(&ok))
		if ok != "ok" {
			t.Fatalf("integrity: %s", ok)
		}
		rows, err := f.s.db.Query(`PRAGMA foreign_key_check`)
		f.must(err)
		broken := rows.Next()
		f.must(rows.Close())
		if broken {
			t.Fatal("a foreign key is broken")
		}
		// The triggers go on working: a message marked read counts, a removed one leaves no word.
		unread := f.folder(f.inbox.ID).Unread
		f.must(f.s.UpdateFlags(ctx, ids[1], true, false))
		if got := f.folder(f.inbox.ID).Unread; got != unread-1 {
			t.Fatalf("unread %d after marking one read, from %d", got, unread)
		}
		f.must(f.s.RemoveMessages(ctx, f.inbox.ID, []uint32{1}))
		if hits := f.search("kangaroo0"); len(hits) != 0 {
			t.Fatalf("a message removed is still found: %v", hits)
		}
	}) {
		return
	}

	if !t.Run("the owner's write goes between two groups of the compaction", func(t *testing.T) {
		f.upsert(f.archive.ID, manyMsgs(400, 20)...)
		_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillCompact)
		f.must(err)
		var mu sync.Mutex
		var order []string
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		var closing sync.Once
		releaseGate := func() { closing.Do(func() { close(release) }) }
		t.Cleanup(releaseGate)
		f.s.WatchGate(func(e GateEvent) {
			if e.Leave {
				return
			}
			mu.Lock()
			order = append(order, e.Op)
			mu.Unlock()
			if e.Op == opCompact {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
		})
		t.Cleanup(func() { f.s.WatchGate(nil) })
		done := make(chan error, 1)
		go func() { done <- f.s.RunUpkeep(ctx, UpkeepOptions{}) }()
		wait.Recv(t, "a group of the compaction", entered)
		owner := make(chan error, 1)
		go func() { owner <- f.s.UpdateFlags(OwnerFirst(ctx), ids[3], true, false) }()
		wait.Until(t, "the owner's write waiting at the gate", func() bool { return f.s.gate.waiters(classFirst) > 0 })
		releaseGate()
		f.must(wait.Recv(t, "the owner's write", owner))
		f.must(wait.Recv(t, "the upkeep's end", done))
		mu.Lock()
		defer mu.Unlock()
		at := slices.Index(order, opCompact)
		if at < 0 || at+1 >= len(order) || order[at+1] == opCompact || !slices.Contains(order[at+1:], opCompact) {
			t.Fatalf("the gate's order %v: the owner's write did not go between two groups", order[max(0, at):])
		}
	}) {
		return
	}

	if !t.Run("statistics are kept outside the gate and the upkeep is wanted once as the mailbox grows", func(t *testing.T) {
		f.s.statsFirst = 20
		f.upsert(f.archive.ID, manyMsgs(300, 8)...)
		refill(t, f.s)
		var mu sync.Mutex
		ops := map[string]int{}
		f.s.WatchGate(func(e GateEvent) {
			if !e.Leave {
				mu.Lock()
				ops[e.Op]++
				mu.Unlock()
			}
		})
		f.must(f.s.RunUpkeep(ctx, UpkeepOptions{}))
		f.s.WatchGate(nil)
		ours := statRows(t, f.s)
		if ops["optimize"] > 0 || len(ours) == 0 || ops[opAnalyze] < len(ours) {
			t.Fatalf("the gate's groups %v for %d figures", ops, len(ours))
		}
		_, err := f.s.db.Exec(`PRAGMA analysis_limit = 0; ANALYZE`)
		f.must(err)
		for idx, stat := range statRows(t, f.s) {
			if ours[idx] != stat {
				t.Errorf("%s: kept %q, ANALYZE makes %q", idx, ours[idx], stat)
			}
		}
		if !f.s.UpkeepIdle() {
			t.Fatal("not idle once a run began after the last want has ended")
		}
		wanted(f.s)
		f.upsert(f.inbox.ID, manyMsgs(900, 3)...)
		if wanted(f.s) {
			t.Fatal("a mailbox grown a little asked for the upkeep")
		}
		f.upsert(f.inbox.ID, manyMsgs(950, 80)...)
		if !wanted(f.s) {
			t.Fatal("a mailbox grown twice over did not ask for the upkeep")
		}
		if wanted(f.s) {
			t.Fatal("the upkeep was wanted twice for one growth")
		}
	}) {
		return
	}

	if !t.Run("the Inbox fills first, and the upkeep yields to an active owner by the hand clock", func(t *testing.T) {
		refill(t, f.s)
		f.s.wantUpkeep()
		c := handClockOn(f.s)
		var mu sync.Mutex
		var entered []time.Time
		f.s.WatchGate(func(e GateEvent) {
			if !e.Leave {
				mu.Lock()
				entered = append(entered, c.Now())
				mu.Unlock()
			}
		})
		t.Cleanup(func() { f.s.WatchGate(nil) })
		first := func() (time.Time, bool) {
			mu.Lock()
			defer mu.Unlock()
			if len(entered) == 0 {
				return time.Time{}, false
			}
			return entered[0], true
		}
		run, stop := context.WithCancel(ctx)
		defer stop()
		f.s.NoteOwner()
		done := make(chan error, 1)
		go func() { done <- f.s.RunUpkeep(run, UpkeepOptions{}) }()
		for range 3 {
			wait.Until(t, "the upkeep waiting on the owner", func() bool { return c.waiting() > 0 })
			if _, ok := first(); ok {
				t.Fatal("a group of the upkeep went on while the owner was active")
			}
			f.s.NoteOwner()
			c.advance(200 * time.Millisecond)
		}
		quiet := c.Now().Add(-200 * time.Millisecond)
		for {
			var at time.Time
			var ok bool
			wait.Until(t, "the upkeep gone on or waiting on the owner", func() bool {
				at, ok = first()
				return ok || c.waiting() > 0
			})
			if ok {
				if at.Before(quiet.Add(ownerIdle)) || at.Sub(quiet) > ownerIdle+time.Second {
					t.Fatalf("the first group entered %v after the owner stopped", at.Sub(quiet))
				}
				break
			}
			c.advance(50 * time.Millisecond)
		}
		stop()
		f.must(wait.Recv(t, "the upkeep's end", done))
	}) {
		return
	}

	if !t.Run("low space pauses the upkeep and Suspend stops it between groups", func(t *testing.T) {
		asBeforeTheMove(t, f.s)
		f.s.ownerClock = nil
		f.s.ownerAt.Store(0)
		f.s.upkeepTurn.Store(0)
		f.s.moveSlice = 0
		waits := make(chan chan time.Time, 16)
		f.s.lowSpaceAfter = func(time.Duration) <-chan time.Time {
			w := make(chan time.Time, 1)
			waits <- w
			return w
		}
		var free atomic.Int64
		free.Store(spaceMargin - 1)
		freeSpace := func() (int64, error) { return free.Load(), nil }
		moved := make(chan int, 1000)
		f.s.WatchGate(func(e GateEvent) {
			if e.Op == opMoveBodies && e.Leave {
				moved <- 1
			}
		})
		t.Cleanup(func() { f.s.WatchGate(nil) })
		done := make(chan error, 1)
		run, stop := context.WithCancel(ctx)
		defer stop()
		go func() { done <- f.s.RunUpkeep(run, UpkeepOptions{FreeSpace: freeSpace}) }()
		wait.Recv(t, "the upkeep to wait for room", waits) <- time.Time{}
		w := wait.Recv(t, "the upkeep to wait for room again", waits)
		if len(moved) > 0 {
			t.Fatal("the move went on with no room")
		}
		free.Store(1 << 40)
		w <- time.Time{}
		wait.Recv(t, "the move went on with room", moved)
		f.must(wait.Recv(t, "the upkeep's end", done))
		if n := rowsHoldingBodies(t, f.s); n != 0 {
			t.Fatalf("%d rows still hold their bodies", n)
		}
		// Suspended, the upkeep stops between groups and the store holds no connection.
		asBeforeTheMove(t, f.s)
		for len(moved) > 0 {
			<-moved
		}
		go func() { done <- f.s.RunUpkeep(ctx, UpkeepOptions{}) }()
		wait.Recv(t, "a group of the move", moved)
		f.must(f.s.Suspend(ctx))
		if err := wait.Recv(t, "the upkeep's end", done); !errors.Is(err, ErrSuspended) {
			t.Fatalf("the upkeep ended with %v, not suspended", err)
		}
		f.must(f.s.Resume())
		if n := rowsHoldingBodies(t, f.s); n == 0 {
			t.Fatalf("the move ended though it was suspended in its first group of %d rows", total)
		}
	}) {
		return
	}

	t.Run("the search index's merge keeps its segments few while mail is written, and ends in one", func(t *testing.T) {
		// Small pages make a merge of the whole index take many steps on a little mail, as a
		// large mailbox's does: FTS5 holds at most 2000 segments, and every write after fails.
		_, err := f.s.db.ExecContext(ctx, `INSERT INTO message_fts (message_fts, rank) VALUES ('pgsz', 64)`)
		f.must(err)
		segments := func() int {
			var n int
			f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT segid) FROM message_fts_idx`).Scan(&n))
			return n
		}
		most := 0
		for i := range 400 {
			ms := make([]msg, 5)
			for j := range ms {
				uid := uint32(10_000 + i*len(ms) + j)
				words := make([]string, 40)
				for k := range words {
					words[k] = fmt.Sprintf("w%d", (int(uid)*7919+k*104729)%5000)
				}
				ms[j] = msg{uid: uid, subject: strings.Join(words, " ")}
			}
			f.upsert(f.inbox.ID, ms...)
			_, err := f.s.mergeStep(ctx)
			f.must(err)
			most = max(most, segments())
		}
		t.Logf("at most %d segments", most)
		if most > 50 {
			t.Fatalf("the index grew to %d segments while mail was written between the merge's steps", most)
		}
		for steps := 0; ; steps++ {
			done, err := f.s.mergeStep(ctx)
			f.must(err)
			if done {
				break
			}
			if steps > 100_000 {
				t.Fatal("the merge never ended")
			}
		}
		if n := segments(); n != 1 {
			t.Fatalf("the merge ended with %d segments", n)
		}
	})
}
