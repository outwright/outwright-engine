// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// dump is every row of the store's tables (FTS's own aside), each value quoted with its type, and
// the schema: what a compaction must leave as it was.
func dump(t *testing.T, s *Store) string {
	t.Helper()
	var b strings.Builder
	tables, err := s.db.Query(`SELECT name, sql FROM sqlite_schema WHERE name NOT LIKE 'message_fts_%'
		AND name NOT LIKE 'sqlite_stat%' ORDER BY type, name`)
	mustOK(t, err)
	var names []string
	for tables.Next() {
		var name string
		var sql *string
		mustOK(t, tables.Scan(&name, &sql))
		if sql != nil {
			fmt.Fprintln(&b, *sql)
			if strings.HasPrefix(*sql, "CREATE TABLE") {
				names = append(names, name)
			}
		}
	}
	mustOK(t, tables.Close())
	for _, name := range append(names, "sqlite_sequence") {
		if name == "store_fill" {
			continue // the upkeep's own progress
		}
		cols, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, name)
		mustOK(t, err)
		var quoted []string
		for cols.Next() {
			var c string
			mustOK(t, cols.Scan(&c))
			quoted = append(quoted, "quote("+quoteName(c)+")")
		}
		mustOK(t, cols.Close())
		rows, err := s.db.Query(`SELECT ` + strings.Join(quoted, ` || ',' || `) + ` FROM ` + quoteName(name) + ` ORDER BY 1`)
		mustOK(t, err)
		for rows.Next() {
			var line string
			mustOK(t, rows.Scan(&line))
			fmt.Fprintln(&b, name, line)
		}
		mustOK(t, rows.Close())
	}
	var search string
	mustOK(t, s.db.QueryRow(`SELECT group_concat(rowid || subject || body, ';') FROM (SELECT rowid, subject, body
		FROM message_fts ORDER BY rowid)`).Scan(&search))
	fmt.Fprintln(&b, search)
	return b.String()
}

// compactToTheEnd runs the compaction a group at a time until it is done: the groups it took.
func compactToTheEnd(t *testing.T, s *Store) int {
	t.Helper()
	for groups := 1; groups < 10_000; groups++ {
		done, err := s.compactStep(ctx)
		mustOK(t, err)
		if done {
			return groups
		}
	}
	t.Fatal("the compaction never ended")
	return 0
}

// compactFixture is bodiesFixture with its bodies back in the rows and moved out again, the
// compaction to do, every kind of child row a message has, and a sealer.
func compactFixture(t *testing.T) (*fixture, []model.MessageID) {
	t.Helper()
	f, ids := bodiesFixture(t)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	opened := f.upsert(f.inbox.ID, msg{uid: 40, subject: "Encrypted message"})[0]
	f.setBody(opened, []byte("-----BEGIN PGP MESSAGE-----"), BodyFacts{Read: true, Protected: true, Decrypted: true,
		Subject: "Inner budget", Preview: "Secret", IndexText: "zebrafinch"})
	f.must(f.s.SetParts(ctx, ids[2], []Part{{Section: "1", Data: []byte("part")}}))
	_, err := f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{{UID: 7, Thread: "t1", Subject: "Re: Hej",
		From: model.Address{Email: "bo@example.org"}, Date: minutes(300), InboxClass: model.InboxFocused,
		MessageIDHeader: "<b@example.org>", References: []string{"<a@example.org>"}}})
	f.must(err)
	f.upsert(f.trash.ID, manyMsgs(100, 70)...)
	asBeforeTheMove(t, f.s)
	moveGroups(t, f.s, -1)
	_, err = f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`,
		fillCompact)
	f.must(err)
	return f, ids
}

// The compaction leaves every row, child row, index, trigger, search entry and sequence as it was,
// with no foreign key broken; and the triggers work after it as before.
func TestCompactionKeepsEveryRowAndChild(t *testing.T) {
	t.Parallel()
	f, ids := compactFixture(t)
	before := dump(t, f.s)
	f.s.moveSlice = 0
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
	rows, err := f.s.db.Query(`PRAGMA foreign_key_check`)
	f.must(err)
	broken := rows.Next()
	f.must(rows.Close())
	if broken {
		t.Fatal("a foreign key is broken")
	}
	var ok string
	f.must(f.s.db.QueryRow(`PRAGMA integrity_check`).Scan(&ok))
	if ok != "ok" {
		t.Fatalf("integrity: %s", ok)
	}
	// The triggers keep the conversations and the people after it: a message marked read counts.
	unread := f.folder(f.inbox.ID).Unread
	f.must(f.s.UpdateFlags(ctx, ids[1], true, false))
	if got := f.folder(f.inbox.ID).Unread; got != unread-1 {
		t.Fatalf("unread %d after marking one read, from %d", got, unread)
	}
	f.must(f.s.RemoveMessages(ctx, f.inbox.ID, []uint32{1}))
	if hits := f.search("kangaroo0"); len(hits) != 0 {
		t.Fatalf("a message removed is still found: %v", hits)
	}
}

// The compaction packs the rows: the table's leaf pages after it are fewer than half those the
// rows took after their bodies moved out.
func TestCompactionPacksTheRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rows := make([]model.MessageRow, 300)
	for i := range rows {
		rows[i] = msg{uid: uint32(i + 1), minutes: float64(i)}.row()
		rows[i].Header = []byte(strings.Repeat("X-Long: header\r\n", 300))
	}
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, rows)
	f.must(err)
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, []byte(strings.Repeat("body ", 2000)), BodyFacts{}))
	}
	asBeforeTheMove(t, f.s)
	moveGroups(t, f.s, -1)
	leaves := func() int {
		var n int
		f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM dbstat WHERE name = 'message' AND pagetype = 'leaf'`).Scan(&n))
		return n
	}
	moved := leaves()
	_, err = f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`,
		fillCompact)
	f.must(err)
	compactToTheEnd(t, f.s)
	if packed := leaves(); packed*2 > moved {
		t.Fatalf("%d leaf pages after the compaction, %d before", packed, moved)
	}
}

// The owner's write waiting while a group of the compaction holds the store goes before the
// compaction's next group.
func TestOwnerWriteDuringCompaction(t *testing.T) {
	t.Parallel()
	f, ids := compactFixture(t)
	f.s.moveSlice = 0
	var mu sync.Mutex
	var order []string
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	f.s.WatchGate(func(e GateEvent) {
		if e.Leave {
			return
		}
		mu.Lock()
		order = append(order, e.Op)
		mu.Unlock()
		if e.Op == opCompact {
			first.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	t.Cleanup(func() { f.s.WatchGate(nil) })
	done := make(chan error, 1)
	go func() { done <- f.s.RunUpkeep(ctx, UpkeepOptions{}) }()
	<-entered
	owner := make(chan error, 1)
	go func() { owner <- f.s.UpdateFlags(OwnerFirst(ctx), ids[1], true, false) }()
	wait.Until(t, "the owner's write waiting at the gate", func() bool { return f.s.gate.waiters(classFirst) > 0 })
	close(release)
	f.must(wait.Recv(t, "the owner's write", owner))
	f.must(wait.Recv(t, "the upkeep's end", done))
	mu.Lock()
	defer mu.Unlock()
	at := -1
	for i, op := range order {
		if op == opCompact && at < 0 {
			at = i
		}
	}
	if at < 0 || at+1 >= len(order) || order[at+1] == opCompact || !slices.Contains(order[at+1:], opCompact) {
		t.Fatalf("the gate's order %v: the owner's write did not go between two groups", order[max(0, at):])
	}
}
