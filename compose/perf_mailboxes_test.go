// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The ready-made mailbox at two sizes, in ~/.local/share/outwright-perf/: outside every checkout, so
// each worktree and branch times the same mail. The small one is cut from a copy of the large, so the
// tests of growth compare one mailbox with itself: the same accounts, events and kind of mail, only
// the number of messages differs. No run makes, changes or replaces either.
const (
	readyLarge = "mailbox.db"
	readySmall = "mailbox-2500.db"
)

const (
	// keepOneIn is how many of a large account's conversations the small mailbox keeps one of.
	keepOneIn = 100
	// smallAccount is the most messages an account has to be kept whole: the sample's own accounts,
	// whose few messages the events are about.
	smallAccount = 1_000
	// removedAtOnce is how many messages are taken out in one write.
	removedAtOnce = 500
)

// TestTheSmallMailboxIsCut cuts the small mailbox from a copy of the large one where there is none:
// make perf-mailboxes, over twenty minutes, once. One that is there is left as it is. No mail is made.
func TestTheSmallMailboxIsCut(t *testing.T) {
	if os.Getenv("CUT_MAILBOX") != "1" {
		t.Skip("make perf-mailboxes runs it")
	}
	small := filepath.Join(sharedDir(t), readySmall)
	if _, err := os.Stat(small); err != nil {
		putStore(t, cutDown(t, copyStore(t, readyStore(t, readyLarge))), small)
	}
	for _, name := range []string{readyLarge, readySmall} {
		path := readyStore(t, name)
		attached := countOf(t, path, "message_attachment")
		if attached == 0 {
			t.Errorf("%s lists no attachment", path)
		}
		t.Logf("%s: %d accounts, %d messages, %d events, %d attachments listed", path, countOf(t, path, "account"),
			countOf(t, path, "message"), countOf(t, path, "event"), attached)
	}
}

// cutDown takes messages out of the store at path, whole conversations at a time, until each large
// account has one in keepOneIn left, and answers a compact copy of it with its upkeep done.
func cutDown(t *testing.T, path string) string {
	t.Helper()
	ctx := context.Background()
	gone := idsOf(t, path, `WITH large AS (SELECT account FROM message GROUP BY account HAVING COUNT(*) > ?),
		kept AS (SELECT account, thread FROM (SELECT account, thread, ROW_NUMBER() OVER (PARTITION BY account ORDER BY thread) AS n
			FROM (SELECT DISTINCT account, thread FROM message WHERE account IN (SELECT account FROM large))) WHERE n % ? = 0)
		SELECT id FROM message WHERE account IN (SELECT account FROM large)
			AND (account, thread) NOT IN (SELECT account, thread FROM kept)`, smallAccount, keepOneIn)
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range slices.Chunk(gone, removedAtOnce) {
		if _, err := db.RemoveGroups(ctx, [][]model.MessageID{chunk}); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// The pages the removed mail left go, and SQLite's figures are taken again: they still tell of
	// the large mailbox, and would have the small one read by the large one's plans.
	compact := filepath.Join(t.TempDir(), "compact.db")
	raw := openRaw(t, path)
	defer raw.Close()
	for _, statement := range []string{`UPDATE store_fill SET at = 0 WHERE step = 'statistics'`, `VACUUM INTO '` + compact + `'`} {
		if _, err := raw.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d messages taken out of the small mailbox", len(gone))
	return upkept(t, compact)
}

// readyStore is the ready-made mailbox named, readyLarge or readySmall, for a test to copy. When this
// checkout's schema is newer than its own, a copy migrated forward is kept in .build/perf and used
// from then on: the shared file is as old as the oldest branch needs it.
func readyStore(t *testing.T, name string) string {
	t.Helper()
	shared := filepath.Join(sharedDir(t), name)
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("no ready-made mailbox: %v. It is kept there and never generated: put a copy of it back (make perf-mailboxes cuts the small one from the large)", err)
	}
	if schemaOf(t, shared) == schemaVersion(t) && !upkeepLeft(t, shared) {
		return shared
	}
	own := filepath.Join(perfDir(t), name)
	if _, err := os.Stat(own); err != nil {
		putStore(t, shared, own)
	}
	migrateForward(t, own)
	return own
}

// sharedDir is where the ready-made mailboxes are, whichever checkout runs.
func sharedDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".local", "share", "outwright-perf")
}

// TestAStoreIsMigratedForward migrates the ready-made store MIGRATE_STORE names forward, once, so
// no perf run does it on its own copy (the perf scripts run it). Nothing without it.
func TestAStoreIsMigratedForward(t *testing.T) {
	path := os.Getenv("MIGRATE_STORE")
	if path == "" {
		t.Skip("MIGRATE_STORE names no store")
	}
	migrateForward(t, path)
}

// migrateForward brings the store kept at path to this checkout's schema and its upkeep to its end,
// when it is older or a step of the upkeep is left; one that is newer is refused.
func migrateForward(t *testing.T, path string) {
	t.Helper()
	has, want := schemaOf(t, path), schemaVersion(t)
	if has > want {
		t.Fatalf("the ready-made store at %s has schema %d, newer than this checkout's %d", path, has, want)
	}
	if has < want || upkeepLeft(t, path) {
		started := time.Now()
		putStore(t, upkept(t, copyStore(t, path)), path)
		t.Logf("%s brought from schema %d to %d, its upkeep done, in %s", path, has, want, time.Since(started).Round(time.Second))
	}
}

// putStore puts a copy of the closed store at from in path's place, whole or not at all.
func putStore(t *testing.T, from, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if log, err := os.Stat(from + "-wal"); err == nil && log.Size() > 0 {
		t.Fatalf("the store at %s has writes left in its log: a copy of it alone would lose them", from)
	}
	if err := copyFile(from, path+".part"); err != nil {
		t.Fatalf("copying the ready-made store: %v", err)
	}
	if err := os.Rename(path+".part", path); err != nil {
		t.Fatal(err)
	}
	// The log of the store that was here belongs to it, not to the one now in its place.
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
}

// perfDir is this checkout's .build/perf.
func perfDir(t *testing.T) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no source path")
	}
	return filepath.Join(filepath.Dir(here), "..", "..", ".build", "perf")
}

// mainPerfDir is the main checkout's .build/perf, from any worktree; perfDir outside git.
func mainPerfDir(t *testing.T) string {
	t.Helper()
	git := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	git.Dir = filepath.Join(perfDir(t), "..", "..")
	common, err := git.Output()
	if err != nil {
		return perfDir(t)
	}
	return filepath.Join(filepath.Dir(strings.TrimSpace(string(common))), ".build", "perf")
}

// upkeepLeft is whether a step of the upkeep of the store at path is not done.
func upkeepLeft(t *testing.T, path string) bool {
	t.Helper()
	var left int
	raw := openRaw(t, path)
	defer raw.Close()
	if err := raw.QueryRow(`SELECT COUNT(*) FROM store_fill WHERE done = 0`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	return left > 0
}

// countOf is how many rows table has in the store at path.
func countOf(t *testing.T, path, table string) int {
	t.Helper()
	var n int
	raw := openRaw(t, path)
	defer raw.Close()
	if err := raw.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// idsOf is the message ids query answers from the store at path.
func idsOf(t *testing.T, path, query string, args ...any) []model.MessageID {
	t.Helper()
	raw := openRaw(t, path)
	defer raw.Close()
	rows, err := raw.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, model.MessageID(id))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// openRaw is the database at path as SQLite has it, without the store. Its caller closes it
// at once: a store closed while another connection is open leaves its last writes in its log.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// schemaVersion is how many migrations a new store has had.
func schemaVersion(t *testing.T) int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schema.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return schemaOf(t, path)
}

// schemaOf is how many migrations the store at path has had.
func schemaOf(t *testing.T, path string) int {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var v int
	if err := raw.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
