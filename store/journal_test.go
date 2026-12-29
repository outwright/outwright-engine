// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
	"time"
)

var journalStart = time.Unix(1_800_000_000, 0).UTC()

func journalRows(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM diagnostics_journal`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
