// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// A group of bodies is timed by the store's clock (OpenOptions.Now): a slice whose time is spent
// ends its transaction at the next body, and a clock standing still writes the group in one.
func TestAGroupOfBodiesIsTimedByTheStoresClock(t *testing.T) {
	for _, c := range []struct {
		name    string
		step    time.Duration
		commits int64
	}{{"an hour a reading", time.Hour, 3}, {"standing still", 0, 1}} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				at = at.Add(c.step)
				return at
			}
			path := filepath.Join(t.TempDir(), "outwright.db")
			s, err := OpenWith(path, OpenOptions{Conns: 1, Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			f := &fixture{t: t, s: s, path: path}
			f.account = f.addAccount("Anna", "anna@example.org", 0)
			for _, folder := range f.folders(f.account.ID) {
				if folder.Kind == model.FolderInbox {
					f.inbox = folder
				}
			}
			ids := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2}, msg{uid: 3})
			var ws []BodyWrite
			for _, id := range ids {
				ws = append(ws, BodyWrite{ID: id, Raw: rawOf("timed"), Facts: BodyFacts{IndexText: "timed"}})
			}
			before := s.Commits()
			f.must(s.SetBodies(ctx, ws))
			if got := s.Commits() - before; got != c.commits {
				t.Errorf("a group of 3 bodies in %d transactions, want %d", got, c.commits)
			}
		})
	}
}
