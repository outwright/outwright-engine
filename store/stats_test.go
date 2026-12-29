// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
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

// wanted is whether the store asked for its upkeep since it was last read.
func wanted(s *Store) bool {
	select {
	case <-s.UpkeepWanted():
		return true
	default:
		return false
	}
}
