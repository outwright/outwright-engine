// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// A store opened with a pool holds at most its connections open, keeps them all when idle (their
// page caches with them), and reads with the cache and the memory map asked; the same after a
// suspend.
func TestThePoolHoldsItsConnections(t *testing.T) {
	t.Parallel()
	s, err := OpenWith(filepath.Join(t.TempDir(), "outwright.db"), OpenOptions{Conns: 3, CacheKiB: 1024, MmapBytes: 1 << 20})
	mustOK(t, err)
	t.Cleanup(func() { _ = s.Close() })
	check := func(when string) {
		t.Helper()
		var held []*sql.Conn
		for range 3 {
			conn, err := s.db.Conn(ctx)
			mustOK(t, err)
			held = append(held, conn)
			var cache, mmap int64
			mustOK(t, conn.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cache))
			mustOK(t, conn.QueryRowContext(ctx, `PRAGMA mmap_size`).Scan(&mmap))
			if cache != -1024 || mmap != 1<<20 {
				t.Errorf("%s: a connection reads with cache %d and map %d", when, cache, mmap)
			}
		}
		// A fourth waits for one of the three: once it waits, it is given up.
		short, cancel := context.WithCancel(ctx)
		waited := s.db.Stats().WaitCount
		extra := make(chan error, 1)
		go func() {
			c, err := s.db.Conn(short)
			if err == nil {
				_ = c.Close()
			}
			extra <- err
		}()
		wait.Until(t, "a fourth connection waiting for one", func() bool { return s.db.Stats().WaitCount > waited })
		cancel()
		if err := wait.Recv(t, "the fourth connection's end", extra); err == nil {
			t.Errorf("%s: a fourth connection opened", when)
		}
		for _, c := range held {
			mustOK(t, c.Close())
		}
		if st := s.db.Stats(); st.Idle != 3 {
			t.Errorf("%s: %d of %d connections kept idle", when, st.Idle, st.OpenConnections)
		}
	}
	check("opened")
	mustOK(t, s.Suspend(context.Background()))
	mustOK(t, s.Resume())
	check("resumed")
}
