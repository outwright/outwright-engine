// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// A store made before the queue lost its set_aside column keeps its queued changes when it is
// migrated, and the queue goes on working; the column is gone.
func TestAQueueMigratedFromBeforeSetAsideWentStillWorks(t *testing.T) {
	all := migrations
	migrations = all[:6]
	t.Cleanup(func() { migrations = all })
	// The account, its Inbox and a message as that schema has them: today's code reads and writes
	// columns it does not have.
	path := filepath.Join(t.TempDir(), "outwright.db")
	f := &fixture{t: t, s: open(t, path), path: path, account: makeAccount("Anna", "anna@example.org", 0)}
	_, err := f.s.db.Exec(`INSERT INTO account (id, email, sort_order, data) VALUES (?, ?, 0, '{}')`,
		string(f.account.ID), f.account.Email)
	f.must(err)
	_, err = f.s.db.Exec(`INSERT INTO folder (account, path, name, kind, uid_validity, is_favorite, delimiter)
		VALUES (?, 'Archive', 'Archive', 'archive', 1, 0, '/')`, string(f.account.ID))
	f.must(err)
	res, err := f.s.db.Exec(`INSERT INTO folder (account, path, name, kind, uid_validity, is_favorite, delimiter)
		VALUES (?, 'INBOX', 'INBOX', 'inbox', 1, 0, '/')`, string(f.account.ID))
	f.must(err)
	inbox, err := res.LastInsertId()
	f.must(err)
	f.inbox = model.Folder{ID: model.FolderID(inbox), Account: f.account.ID, Path: "INBOX", Kind: model.FolderInbox}
	res, err = f.s.db.Exec(`INSERT INTO message (account, folder, uid, thread, from_name, from_email, from_key,
		to_json, cc_json, people_key, subject, preview, date, is_read, is_flagged, has_attachment, is_invitation,
		inbox_class) VALUES (?, ?, 1, 't1', 'Bo', 'bo@example.org', 'bo@example.org', '[]', '[]', '', 'Hej', '', 0, 0, 0, 0, 0, 'focused')`,
		string(f.account.ID), int64(f.inbox.ID))
	f.must(err)
	rowID, err := res.LastInsertId()
	f.must(err)
	id := model.MessageID(rowID)
	f.enqueue(model.Move(id, model.FolderArchive))
	_ = f.s.Close()
	migrations = all
	f.s = open(t, f.path)

	f.enqueue(model.SetRead(id, true))
	p := f.pending()
	if want := []model.Action{model.Move(id, model.FolderArchive), model.SetRead(id, true)}; !sameActions(actions(p), want) {
		t.Fatalf("got %+v", actions(p))
	}
	f.must(f.s.Complete(ctx, p[0].ID))
	if len(f.pending()) != 1 {
		t.Fatal("a completed change is still pending")
	}
	var n int
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('pending_action') WHERE name = 'set_aside'`).Scan(&n))
	if n != 0 {
		t.Error("set_aside is still there")
	}
}
