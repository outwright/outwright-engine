// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Whatever a journal row holds (its class above all), reading the journal never fails or panics,
// and an entry read has a class the engine knows.
func FuzzJournalEntries(f *testing.F) {
	for _, class := range []string{"", "passing", "sign_in", "refused", "owner", "retryable", "\x00", "sign_in "} {
		f.Add(int64(1_800_000_000_000_000_000), "6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9", "mail", "imap.net", class)
	}
	s, err := OpenWith(filepath.Join(f.TempDir(), "outwright.db"), OpenOptions{Conns: 1})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	f.Fuzz(func(t *testing.T, at int64, account, area, code, class string) {
		ctx := context.Background()
		if _, err := s.db.Exec(`DELETE FROM diagnostics_journal`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO diagnostics_journal (time, account, area, code, class) VALUES (?, ?, ?, ?, ?)`,
			at, account, area, code, class); err != nil {
			t.Fatal(err)
		}
		got, err := s.JournalEntries(ctx, time.Time{}, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range got {
			if _, ok := model.ParseFailureClass(string(e.Class)); !ok {
				t.Fatalf("an entry of an unknown class %q", e.Class)
			}
		}
	})
}
