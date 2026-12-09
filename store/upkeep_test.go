// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// smallFillGroups has the store's fill take groups of n rows or threads.
func smallFillGroups(s *Store, n int) {
	s.groups[classUpkeep] = &groupSizer{rows: n, lo: n, hi: n, now: time.Now}
}

// fillProgress is each account's fill: the thread it passed, and whether it is done and cleared.
func fillProgress(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT account, thread, done, cleared FROM conversation_fill`)
	mustOK(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var account string
		var thread sql.NullString
		var done, cleared int64
		mustOK(t, rows.Scan(&account, &thread, &done, &cleared))
		out[account] = fmt.Sprintf("%v %s %d %d", thread.Valid, thread.String, done, cleared)
	}
	mustOK(t, rows.Err())
	return out
}

// refill leaves s as the conversations' migration leaves a store with mail: no conversation, no
// counter, every account unfilled; the people and the copies to fill again too.
func refill(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{`DELETE FROM conversation`,
		`UPDATE folder SET unread_count = 0, unread_focused = 0, unread_other = 0`,
		`DELETE FROM conversation_filled`, `DELETE FROM conversation_recounted`,
		`UPDATE conversation_fill SET thread = NULL, done = 0, cleared = 1`,
		`UPDATE store_fill SET cleared = 0, at = 0, done = 0 WHERE step = '` + fillPeople + `'`,
		`UPDATE store_fill SET at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM message), done = 0 WHERE step = '` + fillCopies + `'`,
	} {
		_, err := s.db.Exec(q)
		mustOK(t, err)
	}
}

func fillToTheEnd(t *testing.T, s *Store) int {
	t.Helper()
	for steps := 1; steps < 10_000; steps++ {
		done, err := s.fillStep(ctx)
		mustOK(t, err)
		if done {
			return steps
		}
	}
	t.Fatal("the fill never ended")
	return 0
}

// While the fill is under way, group by group, with mail moved, threads merged and split and
// everything else changing between its groups, every list (each folder's, and every Inbox
// together over a filled account and an unfilled one) and every count is right; at its end the
// conversations are a recount.
func TestListDuringFill(t *testing.T) {
	t.Parallel()
	listDuringFill(t, 3, 60)
}

// listDuringFill is TestListDuringFill over a store of n messages, its changes chosen by seed.
func listDuringFill(t *testing.T, seed uint64, n int) {
	t.Helper()
	m := newMailStore(t, seed, n)
	m.keepKinds = true
	refill(t, m.s)
	smallFillGroups(m.s, 3)
	for step := 0; ; step++ {
		done, err := m.s.fillStep(ctx)
		mustOK(t, err)
		if done {
			break
		}
		if step > 5000 {
			t.Fatal("the fill never ended")
		}
		for range 2 {
			m.change()
		}
		sameAsTodaySome(t, m.s, fmt.Sprintf("fill step %d", step), m.rnd, 30)
		sameCounts(t, m)
	}
	sameAsRecount(t, m.s, "the fill")
	sameAsToday(t, m.s, "the fill")
}

// sameCounts fails the test when a folder's unread count, or the Inboxes', differs from a count of
// its messages.
func sameCounts(t *testing.T, m *mailStore) {
	t.Helper()
	all := 0
	focused := 0
	for _, a := range m.accounts() {
		for _, f := range m.folders[a] {
			var want, wantFocused int
			mustOK(t, m.s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(inbox_class = 'focused'), 0) FROM message
				WHERE folder = ? AND is_read = 0`, int64(f.ID)).Scan(&want, &wantFocused))
			got, err := m.s.UnreadCountIn(ctx, f.ID)
			mustOK(t, err)
			held, err := m.s.Folder(ctx, f.ID)
			mustOK(t, err)
			if got != want || held.Unread != want {
				t.Fatalf("folder %d: %d and %d unread, want %d", f.ID, got, held.Unread, want)
			}
			if f.Kind == model.FolderInbox {
				all, focused = all+want, focused+wantFocused
			}
		}
	}
	if got, err := m.s.UnreadCount(ctx, false); err != nil || got != all {
		t.Fatalf("the Inboxes: %d unread (%v), want %d", got, err, all)
	}
	if got, err := m.s.UnreadCount(ctx, true); err != nil || got != focused {
		t.Fatalf("the Inboxes' Focused: %d unread (%v), want %d", got, err, focused)
	}
}

// A fill stopped part way, the store closed and opened again, goes on from where it stopped.
func TestFillResumes(t *testing.T) {
	m := newMailStore(t, 9, 150)
	refill(t, m.s)
	smallFillGroups(m.s, 4)
	for range 12 {
		done, err := m.s.fillStep(ctx)
		mustOK(t, err)
		if done {
			t.Fatal("the fill ended before the test could stop it")
		}
	}
	before := fillProgress(t, m.s)
	mustOK(t, m.s.Close())
	m.s = open(t, m.path)
	if after := fillProgress(t, m.s); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("the fill's progress was %v, opened again it is %v", before, after)
	}
	smallFillGroups(m.s, 4)
	fillToTheEnd(t, m.s)
	sameAsRecount(t, m.s, "the fill resumed")
}

// The rows the triggers make during the fill, of threads the fill has passed and of threads it has
// still to reach, end as the recount's: no message counted twice.
func TestFillReplacesWhatTriggersMade(t *testing.T) {
	m := newMailStore(t, 13, 150)
	refill(t, m.s)
	smallFillGroups(m.s, 5)
	for range 40 {
		done, err := m.s.fillStep(ctx)
		mustOK(t, err)
		if done {
			break
		}
	}
	// New mail in every thread, passed or not, and in threads new to the store.
	threads, err := textColumn(ctx, m.s.db, `SELECT DISTINCT thread FROM message`)
	mustOK(t, err)
	for i, thread := range threads {
		m.uid++
		_, err := m.s.UpsertMessages(ctx, m.inbox.ID, []model.MessageRow{{UID: m.uid, Thread: model.ThreadID(thread),
			From: model.Address{Email: "bo@example.org"}, Subject: "Hej", Date: minutes(float64(600 + i)),
			InboxClass: model.InboxOther}})
		mustOK(t, err)
	}
	for range 10 {
		m.insert()
	}
	fillToTheEnd(t, m.s)
	sameAsRecount(t, m.s, "the fill")
	// Filling again from a store whose rows are right leaves them right.
	refill(t, m.s)
	fillToTheEnd(t, m.s)
	sameAsRecount(t, m.s, "a second fill")
}

// A store made before conversations were kept has its accounts' mail listed and counted from the
// messages once migrated, and filled by upkeep.
func TestAStoreFromBeforeConversationsIsFilled(t *testing.T) {
	m := newMailStore(t, 19, 150)
	m.keepKinds = true
	// The store as the migration leaves one with mail: no conversation, no counter, nothing filled.
	m.exec(`DELETE FROM conversation`)
	m.exec(`UPDATE folder SET unread_count = 0, unread_focused = 0, unread_other = 0`)
	m.exec(`UPDATE conversation_fill SET thread = NULL, done = 0, cleared = 1`)
	sameAsToday(t, m.s, "the migration")
	sameCounts(t, m)
	mustOK(t, m.s.RunUpkeep(ctx, UpkeepOptions{}))
	sameAsRecount(t, m.s, "the fill")
	sameAsToday(t, m.s, "the fill")
	sameCounts(t, m)
}

// The migration leaves every account held unfilled, and an account added after it filled.
func TestTheMigrationMarksAccountsUnfilled(t *testing.T) {
	all := migrations
	migrations = all[:slices.Index(all, conversationsMigration())]
	t.Cleanup(func() { migrations = all })
	path := t.TempDir() + "/outwright.db"
	s := open(t, path)
	_, err := s.db.Exec(`INSERT INTO account (id, email, sort_order, data) VALUES ('held', 'held@example.org', 0, '{}')`)
	mustOK(t, err)
	mustOK(t, s.Close())
	migrations = all
	s = open(t, path)
	mustOK(t, s.SaveAccount(ctx, makeAccount("New", "new@example.org", 1)))
	var unfilled, filled int
	mustOK(t, s.db.QueryRow(`SELECT COALESCE(SUM(done = 0 AND account = 'held'), 0), COALESCE(SUM(done = 1 AND account != 'held'), 0)
		FROM conversation_fill`).Scan(&unfilled, &filled))
	if unfilled != 1 || filled != 1 {
		t.Fatalf("held unfilled %d, new filled %d", unfilled, filled)
	}
}

// inboxesFilled is whether every Inbox reads its conversations, and how many accounts are filled.
func inboxesFilled(t *testing.T, s *Store) (bool, int) {
	t.Helper()
	folders, err := s.listedFolders(ctx, 0)
	mustOK(t, err)
	all := len(folders) > 0
	for _, f := range folders {
		all = all && f.filled
	}
	var accounts int
	mustOK(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_fill WHERE done = 1`).Scan(&accounts))
	return all, accounts
}

// The fill does the Inboxes first, newest mail first, so the Inbox the owner opens reads its
// conversations before any account's other folders are filled; every list stays right meanwhile.
func TestInboxFillsFirst(t *testing.T) {
	m := newMailStore(t, 29, 200)
	m.keepKinds = true
	refill(t, m.s)
	smallFillGroups(m.s, 4)
	for step := 0; ; step++ {
		if step > 5000 {
			t.Fatal("the Inboxes were never filled")
		}
		inboxes, accounts := inboxesFilled(t, m.s)
		if inboxes {
			if accounts > 0 {
				t.Fatalf("%d accounts were filled before the Inboxes were", accounts)
			}
			break
		}
		_, err := m.s.fillStep(ctx)
		mustOK(t, err)
		m.change()
		sameAsTodaySome(t, m.s, fmt.Sprintf("fill step %d", step), m.rnd, 20)
		sameCounts(t, m)
	}
	fillToTheEnd(t, m.s)
	sameAsRecount(t, m.s, "the fill")
	sameAsToday(t, m.s, "the fill")
}

// searchSegments is how many segments the search index is in: each a b-tree a check of a word
// seeks in.
func searchSegments(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	mustOK(t, s.db.QueryRow(`SELECT COUNT(DISTINCT segid) FROM message_fts_idx`).Scan(&n))
	return n
}

// The upkeep merges the search index's segments into one, in groups, so a word checked seeks one
// b-tree, not one per write that added mail.
func TestUpkeepMergesTheSearchIndex(t *testing.T) {
	f := newFixture(t)
	for uid := uint32(1); uid <= 60; uid++ {
		f.upsert(f.inbox.ID, msg{uid: uid, subject: fmt.Sprintf("meeting %d", uid)})
	}
	if n := searchSegments(t, f.s); n < 2 {
		t.Fatalf("the index is in %d segments before the upkeep", n)
	}
	smallFillGroups(f.s, 1)
	var groups int
	f.s.WatchGate(func(e GateEvent) {
		if e.Op == opMerge && !e.Leave {
			groups++
		}
	})
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	if n := searchSegments(t, f.s); n != 1 {
		t.Fatalf("the index is in %d segments after the upkeep", n)
	}
	if groups < 2 {
		t.Fatalf("merged in %d groups", groups)
	}
}

// The upkeep yields to the owner: while the owner's commands come every 200 ms no group of it
// enters the write gate, and once they have stopped for ownerIdle it goes on.
func TestUpkeepYieldsToAnActiveOwner(t *testing.T) {
	t.Parallel()
	f, _ := compactFixture(t)
	f.s.moveSlice = 0
	c := handClockOn(f.s)
	var mu sync.Mutex
	var entered []time.Time
	f.s.WatchGate(func(e GateEvent) {
		if !e.Leave { // nothing but the upkeep writes here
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
	for range 8 {
		// The upkeep waits on the owner: it has not gone on, and does not while they act.
		wait.Until(t, "the upkeep waiting on the owner", func() bool { return c.waiting() > 0 })
		if _, ok := first(); ok {
			t.Fatal("a group of the upkeep went on while the owner was active")
		}
		f.s.NoteOwner()
		c.advance(200 * time.Millisecond)
	}
	// The owner's last act was 200 ms before now.
	quiet := c.Now().Add(-200 * time.Millisecond)
	// The owner has stopped: the clock moves on by the upkeep's own waits until it goes on.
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
		if c.Now().Sub(quiet) > ownerIdle+time.Second {
			t.Fatal("the upkeep never went on after the owner stopped")
		}
		c.advance(50 * time.Millisecond)
	}
	stop()
	mustOK(t, wait.Recv(t, "the upkeep's end", done))
}

// The upkeep is idle once a run begun after the store last asked for it has ended: not while one
// runs, nor while one is wanted.
func TestUpkeepIsIdleOnceARunAfterTheLastWantHasEnded(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "hello"})
	f.s.wantUpkeep()
	if f.s.UpkeepIdle() {
		t.Fatal("idle while the upkeep is wanted")
	}
	var groups, idleDuring int
	f.s.WatchGate(func(e GateEvent) {
		if !e.Leave {
			groups++
			if f.s.UpkeepIdle() {
				idleDuring++
			}
		}
	})
	t.Cleanup(func() { f.s.WatchGate(nil) })
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	if groups == 0 || idleDuring != 0 {
		t.Fatalf("idle in %d of %d groups of a run", idleDuring, groups)
	}
	if !f.s.UpkeepIdle() {
		t.Fatal("not idle once the run ended")
	}
	f.s.wantUpkeep()
	if f.s.UpkeepIdle() {
		t.Fatal("idle once wanted again")
	}
}
