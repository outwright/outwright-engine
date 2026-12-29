// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// smallFillGroups has the store's fill take groups of n rows or threads.
func smallFillGroups(s *Store, n int) {
	fixGroups(s, n)
}

// refill leaves s as the conversations' migration leaves a store with mail: no conversation, no
// counter, every account unfilled; the people and the copies to fill again too.
func refill(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{`DELETE FROM conversation`,
		`UPDATE folder SET unread_count = 0, unread_focused = 0, unread_other = 0`,
		`DELETE FROM conversation_filled`, `DELETE FROM conversation_recounted`,
		`UPDATE conversation_fill SET thread = NULL, done = 0, cleared = 1`,
		`UPDATE store_fill SET cleared = 0, at = 0, done = 0 WHERE step = '` + fillPeople + `'`,
		`UPDATE store_fill SET at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM message), done = 0 WHERE step = '` + fillCopies + `'`,
	} {
		_, err := s.db.Exec(q)
		mustOK(t, err)
	}
}

// sameCounts fails the test when a folder's unread count, or the Inboxes', differs from a count of
// its messages.
func sameCounts(t *testing.T, m *mailStore) {
	t.Helper()
	all := 0
	focused := 0
	for _, a := range m.accounts() {
		for _, f := range m.folders[a] {
			var want, wantFocused int
			mustOK(t, m.s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(inbox_class = 'focused'), 0) FROM message
				WHERE folder = ? AND is_read = 0`, int64(f.ID)).Scan(&want, &wantFocused))
			got, err := m.s.UnreadCountIn(ctx, f.ID)
			mustOK(t, err)
			held, err := m.s.Folder(ctx, f.ID)
			mustOK(t, err)
			if got != want || held.Unread != want {
				t.Fatalf("folder %d: %d and %d unread, want %d", f.ID, got, held.Unread, want)
			}
			if f.Kind == model.FolderInbox {
				all, focused = all+want, focused+wantFocused
			}
		}
	}
	if got, err := m.s.UnreadCount(ctx, false); err != nil || got != all {
		t.Fatalf("the Inboxes: %d unread (%v), want %d", got, err, all)
	}
	if got, err := m.s.UnreadCount(ctx, true); err != nil || got != focused {
		t.Fatalf("the Inboxes' Focused: %d unread (%v), want %d", got, err, focused)
	}
}

// listDuringFill is TestListDuringFill over a store of n messages, its changes chosen by seed.
func listDuringFill(t *testing.T, seed uint64, n int) {
	t.Helper()
	m := newMailStore(t, seed, n)
	m.keepKinds = true
	refill(t, m.s)
	smallFillGroups(m.s, 3)
	for step := 0; ; step++ {
		done, err := m.s.fillStep(ctx)
		mustOK(t, err)
		if done {
			break
		}
		if step > 5000 {
			t.Fatal("the fill never ended")
		}
		for range 2 {
			m.change()
		}
		sameAsTodaySome(t, m.s, fmt.Sprintf("fill step %d", step), m.rnd, 30)
		sameCounts(t, m)
	}
	sameAsRecount(t, m.s, "the fill")
	sameAsToday(t, m.s, "the fill")
}
