// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// statRows are sqlite_stat1's figures of the indexes, by index; a search index's own tables, which
// SQLite plans no query of ours on, left out.
func statRows(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT idx, stat FROM sqlite_stat1 WHERE idx IS NOT NULL AND NOT EXISTS (SELECT 1
		FROM sqlite_schema v WHERE v.sql LIKE 'CREATE VIRTUAL TABLE%' AND substr(tbl, 1, length(v.name) + 1) = v.name || '_')`)
	mustOK(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var idx, stat string
		mustOK(t, rows.Scan(&idx, &stat))
		out[idx] = stat
	}
	mustOK(t, rows.Err())
	return out
}

// The upkeep keeps SQLite's figures of every index as SQLite's own ANALYZE makes them, with no
// analysis inside the write gate: each group of it writes one index's figure.
func TestStatisticsAreKeptOutsideTheGate(t *testing.T) {
	t.Parallel()
	f, _ := compactFixture(t)
	f.upsert(f.archive.ID, manyMsgs(300, 50)...)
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
	t.Cleanup(func() { f.s.WatchGate(nil) })
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	f.s.WatchGate(nil)
	ours := statRows(t, f.s)
	if ops["optimize"] > 0 || ops[opAnalyze] < len(ours) {
		t.Fatalf("the gate's groups %v for %d figures", ops, len(ours))
	}
	_, err := f.s.db.Exec(`PRAGMA analysis_limit = 0; ANALYZE`)
	mustOK(t, err)
	theirs := statRows(t, f.s)
	for idx, stat := range theirs {
		if ours[idx] != stat {
			t.Errorf("%s: kept %q, ANALYZE makes %q", idx, ours[idx], stat)
		}
	}
}

// figureOf is the rows sqlite_stat1 says the index holds, 0 for none kept.
func figureOf(t *testing.T, s *Store, idx string) int {
	t.Helper()
	var n, has int
	mustOK(t, s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&has))
	if has == 0 {
		return 0
	}
	if stat, ok := statRows(t, s)[idx]; ok {
		_, err := fmt.Sscanf(stat, "%d", &n)
		mustOK(t, err)
	}
	return n
}

// wanted is whether the store asked for its upkeep since it was last read.
func wanted(s *Store) bool {
	select {
	case <-s.UpkeepWanted():
		return true
	default:
		return false
	}
}

// A new install's first mail has SQLite's figures kept, and a mailbox grown by a factor since has
// them kept again, with no fill to do: the store asks for its upkeep as the mail comes.
func TestStatisticsFollowTheMailboxAsItGrows(t *testing.T) {
	f := newFixture(t)
	was := statsFirst
	statsFirst = 20
	t.Cleanup(func() { statsFirst = was })
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	wanted(f.s)
	if n := figureOf(t, f.s, "message_folder_date"); n != 0 {
		t.Fatalf("figures kept of an empty mailbox: %d", n)
	}
	f.upsert(f.inbox.ID, manyMsgs(1, 25)...)
	if !wanted(f.s) {
		t.Fatal("the first mail did not ask for the upkeep")
	}
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	if n := figureOf(t, f.s, "message_folder_date"); n != 25 {
		t.Fatalf("after the first mail the figures say %d rows, want 25", n)
	}
	f.upsert(f.inbox.ID, manyMsgs(100, 10)...)
	if wanted(f.s) {
		t.Fatal("a mailbox grown a little asked for the upkeep")
	}
	f.upsert(f.inbox.ID, manyMsgs(200, 30)...)
	if !wanted(f.s) {
		t.Fatal("a mailbox grown twice over did not ask for the upkeep")
	}
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	if n := figureOf(t, f.s, "message_folder_date"); n != 65 {
		t.Fatalf("after it grew the figures say %d rows, want 65", n)
	}
}

// A table empty when the figures are kept (the queue of changes, most of the time) is not planned
// as empty once it fills: a read of it by an index still seeks, never scans what has queued since.
func TestAnEmptyTableIsNotPlannedAsEmptyOnceItFills(t *testing.T) {
	f := newFixture(t)
	was := statsFirst
	statsFirst = 20
	t.Cleanup(func() { statsFirst = was })
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 300)...)
	mustOK(t, f.s.RunUpkeep(ctx, UpkeepOptions{}))
	for _, id := range ids {
		_, err := f.s.Enqueue(ctx, model.SetFlagged(id, true))
		mustOK(t, err)
	}
	f.s.renewConnections()
	rows, err := f.s.db.Query(`EXPLAIN QUERY PLAN SELECT id FROM pending_action WHERE json_extract(action, '$.kind') = ?
		AND account = ? AND json_extract(action, '$.message') = ?`, string(model.ActionSend), string(f.account.ID), int64(ids[0]))
	mustOK(t, err)
	defer rows.Close()
	for rows.Next() {
		var a, b, c int
		var detail string
		mustOK(t, rows.Scan(&a, &b, &c, &detail))
		if strings.HasPrefix(detail, "SCAN") {
			t.Errorf("the queue of %d changes is read by %q", len(ids), detail)
		}
	}
	mustOK(t, rows.Err())
}
