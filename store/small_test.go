// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"path/filepath"
	"testing"
)

// A store opened small (the phone's notification extension's, within its memory limit) keeps at
// most that much of the database's pages in memory on every connection it opens, also after a
// suspension; one opened as ever keeps SQLite's own.
func TestASmallStoreBoundsEveryConnectionsCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outwright.db")
	small, err := OpenSmall(path, 256)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = small.Close() }()
	cached := func(s *Store) []int {
		ctx := context.Background()
		var held []int
		for range 3 {
			c, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			var kib int
			if err := c.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&kib); err != nil {
				t.Fatal(err)
			}
			held = append(held, kib)
		}
		return held
	}
	check := func(when string) {
		for _, kib := range cached(small) {
			// A negative cache_size is a size in KiB, a positive one a count of pages.
			if kib >= 0 || -kib > 256 {
				t.Errorf("%s: a connection caches %d", when, kib)
			}
		}
	}
	check("opened")
	if err := small.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := small.Resume(); err != nil {
		t.Fatal(err)
	}
	check("resumed")
	// An ordinary store, of as many connections as it is asked for at once.
	usual, err := Open(filepath.Join(t.TempDir(), "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = usual.Close() }()
	for _, kib := range cached(usual) {
		if kib == -256 {
			t.Errorf("an ordinary store caches %d", kib)
		}
	}
}
