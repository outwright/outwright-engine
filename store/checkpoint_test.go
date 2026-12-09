// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"database/sql"
	"os"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// walSize is the size of the store's write-ahead log, 0 for none.
func walSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path + "-wal")
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// The write-ahead log does not stay grown: once the reads that kept it from being emptied end, the
// writes that go on empty it again, as SQLite's own checkpoints never shrink it.
func TestTheLogIsEmptiedAgainAfterAReadHeldItOpen(t *testing.T) {
	was := checkpointEvery
	checkpointEvery = 20
	t.Cleanup(func() { checkpointEvery = was })
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 60)...)
	// A read held open all the while the log grows, by another process's connection: nothing
	// written meanwhile can leave it.
	other, err := sql.Open("sqlite", "file:"+f.path)
	f.must(err)
	t.Cleanup(func() { _ = other.Close() })
	reader, err := other.Conn(ctx)
	f.must(err)
	_, err = reader.ExecContext(ctx, `BEGIN`)
	f.must(err)
	var n int
	f.must(reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM message`).Scan(&n))
	for _, id := range ids[:40] {
		f.must(f.s.SetBody(ctx, id, append(rawOf("ord"), make([]byte, 200_000)...), BodyFacts{IndexText: "ord"}))
	}
	grown := walSize(t, f.path)
	if grown < 4<<20 {
		t.Fatalf("the log grew to %d bytes only", grown)
	}
	_, err = reader.ExecContext(ctx, `COMMIT`)
	f.must(err)
	f.must(reader.Close())
	for _, id := range ids[40:] {
		f.must(f.s.UpdateFlags(ctx, id, true, false))
	}
	if now := walSize(t, f.path); now > grown/4 {
		t.Errorf("the log is %d bytes, from %d: never emptied", now, grown)
	}
	var m model.MessageRow
	if m, err = f.s.Message(ctx, ids[0]); err != nil || !m.HasBody {
		t.Errorf("a body written before the log was emptied is gone: %v", err)
	}
}

// A write never copies the log into the database as it commits (SQLite's own checkpoint would,
// inside the write gate): the store's checkpoint does, after the gate is let go, once the log
// passes its size.
func TestNoCommitCopiesTheLogIntoTheDatabase(t *testing.T) {
	f := newFixture(t)
	f.s.walLimit = 1 << 40
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 20)...)
	f.must(f.s.Checkpoint(ctx))
	before, err := os.ReadFile(f.path)
	f.must(err)
	// Over 1,000 pages, where SQLite's own checkpoint would copy them.
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, append(rawOf("ord"), make([]byte, 300_000)...), BodyFacts{IndexText: "ord"}))
	}
	after, err := os.ReadFile(f.path)
	f.must(err)
	if !bytes.Equal(before, after) {
		t.Fatal("a commit copied the log into the database")
	}
	f.s.walLimit = 1 << 20
	f.must(f.s.UpdateFlags(ctx, ids[0], true, false))
	if after, err = os.ReadFile(f.path); err != nil || bytes.Equal(before, after) {
		t.Fatalf("the log past its size was not copied into the database: %v", err)
	}
}

// A log past its size that a read keeps from being emptied is copied into the database once, not
// after every write that follows: each checkpoint the store runs waits for the reads under way.
func TestCheckpointRunsOncePerThreshold(t *testing.T) {
	f := newFixture(t)
	f.s.walLimit = 1 << 40
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 40)...)
	other, err := sql.Open("sqlite", "file:"+f.path)
	f.must(err)
	t.Cleanup(func() { _ = other.Close() })
	reader, err := other.Conn(ctx)
	f.must(err)
	_, err = reader.ExecContext(ctx, `BEGIN`)
	f.must(err)
	var n int
	f.must(reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM message`).Scan(&n))
	for _, id := range ids[:25] {
		f.must(f.s.SetBody(ctx, id, append(rawOf("ord"), make([]byte, 200_000)...), BodyFacts{IndexText: "ord"}))
	}
	if grown := walSize(t, f.path); grown < 4<<20 {
		t.Fatalf("the log grew to %d bytes only", grown)
	}
	f.s.walLimit = 4 << 20
	before := f.s.checkpoints.Load()
	for _, id := range ids[25:35] {
		f.must(f.s.UpdateFlags(ctx, id, true, false))
	}
	if ran := f.s.checkpoints.Load() - before; ran != 1 {
		t.Errorf("ten writes past the log's size ran %d checkpoints", ran)
	}
	_, err = reader.ExecContext(ctx, `COMMIT`)
	f.must(err)
}
