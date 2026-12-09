// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestMessageByUIDIsASearch: finding a folder's message by its uid, as every row sync writes does,
// reads the folder's uid index, never every message of the folder.
func TestMessageByUIDIsASearch(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	for _, q := range []string{
		`SELECT id FROM message WHERE ` + byFolderUID,
		`UPDATE message SET email_id = ? WHERE ` + byFolderUID,
		`UPDATE message SET keywords = ? WHERE ` + byFolderUID,
		`DELETE FROM message WHERE ` + byFolderUID + ` AND id != ?`,
	} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q, "x", 1, 2, 3)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if !strings.Contains(strings.Join(plan, "\n"), "message_folder_uid") {
			t.Errorf("%s:\n%s", q, strings.Join(plan, "\n"))
		}
	}
}

// TestRemovalsByUIDAreSearches: removing a folder's messages by uid (those the server no longer
// has, and the one a uid given to another takes the place of), and finding the uids moved away
// from it, read the folder's uid index, never every message of the folder.
func TestRemovalsByUIDAreSearches(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	for _, q := range []string{removeByUIDs, movedAway, numberTaken} {
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+q, 1, "[2,3]")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if text := strings.Join(plan, "\n"); !strings.Contains(text, "message_folder_uid") {
			t.Errorf("%s:\n%s", q, text)
		}
	}
}
