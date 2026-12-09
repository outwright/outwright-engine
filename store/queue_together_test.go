// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// keptMessages is each message's place and marks, as the changes leave them.
const keptMessages = `SELECT id || '|' || folder || '|' || uid || '|' || is_read || '|' || is_flagged || '|' || extra_copy
	FROM message ORDER BY id`

// keptQueue is each queued change with where its message was.
const keptQueue = `SELECT account || '|' || action || '|' || COALESCE(source_folder, '') || '|' || source_uid FROM pending_action
	ORDER BY id`

// ownersChanges are up to n changes of the owner's to the store's messages, a message often changed
// more than once (moved, then marked, then moved again) among them, and deleted at most once.
func ownersChanges(t *testing.T, p *peopleStore, n int) []model.Action {
	t.Helper()
	var held []int64
	accountOf := map[int64]string{}
	for range n / 3 {
		if id, account, _, ok := p.anyMessage(); ok && !slices.Contains(held, id) {
			held = append(held, id)
			accountOf[id] = account
		}
	}
	kinds := []model.FolderKind{model.FolderArchive, model.FolderTrash, model.FolderJunk, model.FolderInbox}
	out := make([]model.Action, 0, n)
	for range n {
		if len(held) == 0 {
			break
		}
		at := p.rnd.IntN(len(held))
		id := held[at]
		m := model.MessageID(id)
		switch p.rnd.IntN(5) {
		case 0:
			// A delete in the Trash removes the message: nothing comes to it after.
			out = append(out, model.Delete(m))
			held = slices.Delete(held, at, at+1)
		case 1:
			// A kind the account has a folder of: any other is refused before the change is made.
			folders := p.folders[model.AccountID(accountOf[id])]
			kind := kinds[p.rnd.IntN(len(kinds))]
			if !slices.ContainsFunc(folders, func(f model.Folder) bool { return f.Kind == kind }) {
				kind = model.FolderTrash
			}
			out = append(out, model.Move(m, kind))
		case 2:
			folders := p.folders[model.AccountID(accountOf[id])]
			out = append(out, model.MoveTo(m, folders[p.rnd.IntN(len(folders))].ID))
		case 3:
			out = append(out, model.SetRead(m, p.rnd.IntN(2) == 0))
		default:
			out = append(out, model.SetFlagged(m, p.rnd.IntN(2) == 0))
		}
	}
	return out
}

// twin is a store of its own holding what s holds.
func twin(t *testing.T, s *Store) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "twin.db")
	_, err := s.db.Exec(`VACUUM INTO ?`, path)
	mustOK(t, err)
	copied, err := Open(path)
	mustOK(t, err)
	t.Cleanup(func() { _ = copied.Close() })
	return copied
}

// The owner's changes to many messages, made together in one EnqueueAll, leave the messages, their
// conversations, people and copies and the queue as the same changes made one by one do.
func TestChangesMadeTogetherLeaveWhatOneByOneLeaves(t *testing.T) {
	t.Parallel()
	changesMadeTogetherLeaveWhatOneByOneLeaves(t, 40, 50)
}

// changesMadeTogetherLeaveWhatOneByOneLeaves is TestChangesMadeTogetherLeaveWhatOneByOneLeaves for
// up to the given number of the owner's changes, chosen by seed.
func changesMadeTogetherLeaveWhatOneByOneLeaves(t *testing.T, seed uint64, n int) {
	t.Helper()
	together := newPeopleStore(t, seed, 150)
	filled(t, together.s)
	alone := twin(t, together.s)
	changes := ownersChanges(t, together, n)
	ids, err := together.s.EnqueueAll(ctx, changes)
	mustOK(t, err)
	for i, a := range changes {
		id, err := alone.Enqueue(ctx, a)
		mustOK(t, err)
		if (id == 0) != (ids[i] == 0) {
			t.Fatalf("seed %d, change %d (%s): queued %v together, %v alone", seed, i, a.Kind, ids[i] != 0, id != 0)
		}
	}
	for _, q := range []string{keptMessages, keptConversations, keptFolders, keptPeople, keptPersonMessages, keptQueue} {
		if want, got := lines(t, alone, q), lines(t, together.s, q); !slices.Equal(want, got) {
			t.Fatalf("seed %d: made together differs from one by one:\n%s", seed, difference(want, got))
		}
	}
	sameAsRecount(t, together.s, fmt.Sprintf("seed %d", seed))
	peopleAsRecount(t, together.s, fmt.Sprintf("seed %d", seed))
	copiesAsRecount(t, together.s, fmt.Sprintf("seed %d", seed))
}
