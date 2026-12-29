// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"database/sql"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// A store file as it ages: opened at an older schema and migrated, refused when newer, sealed with a
// key that is later lost, and its write-ahead log emptied as writes go by.
func TestMigrationsAndSealing(t *testing.T) {
	root := t
	var f *fixture
	var id model.MessageID

	if !t.Run("an old store is migrated, keeps its data and queue, and has its fills pending; a newer one is refused", func(t *testing.T) {
		all := migrations
		migrations = all[:6]
		t.Cleanup(func() { migrations = all })
		path := root.TempDir() + "/outwright.db"
		f = &fixture{t: root, s: open(root, path), path: path, account: makeAccount("Anna", "anna@example.org", 0)}
		_, err := f.s.db.Exec(`INSERT INTO account (id, email, sort_order, data) VALUES (?, ?, 0, '{}')`, string(f.account.ID), f.account.Email)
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
		id = model.MessageID(rowID)
		move, err := encodeAction(model.Move(id, model.FolderArchive))
		f.must(err)
		_, err = f.s.db.Exec(`INSERT INTO pending_action (account, action, source_folder, source_uid) VALUES (?, ?, ?, 1)`,
			string(f.account.ID), move, int64(f.inbox.ID))
		f.must(err)
		f.must(f.s.Close())
		migrations = all
		f.s = open(root, f.path)
		f.enqueue(model.SetRead(id, true))
		p := f.pending()
		if want := []model.Action{model.Move(id, model.FolderArchive), model.SetRead(id, true)}; !sameActions(actions(p), want) {
			t.Fatalf("got %+v", actions(p))
		}
		f.must(f.s.Complete(ctx, p[0].ID))
		var n int
		f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('pending_action') WHERE name = 'set_aside'`).Scan(&n))
		if n != 0 {
			t.Fatal("a column the schema dropped is still there")
		}
		f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n))
		if n != len(migrations) {
			t.Fatalf("%d migrations recorded, want %d", n, len(migrations))
		}
		if done, err := fillDone(ctx, f.s.db, fillPeople); err != nil || done {
			t.Fatalf("the people fill after a migration: done %v %v", done, err)
		}
		f.must(f.s.RunUpkeep(ctx, UpkeepOptions{}))
		if done, err := fillDone(ctx, f.s.db, fillPeople); err != nil || !done {
			t.Fatalf("the people fill after the upkeep: done %v %v", done, err)
		}
		_, err = f.s.db.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, len(migrations)+1)
		f.must(err)
		f.must(f.s.Close())
		if again, err := Open(f.path); !errors.Is(err, ErrNewerSchema) {
			if again != nil {
				_ = again.Close()
			}
			t.Fatalf("a newer store was opened: %v", err)
		}
		other, err := sql.Open("sqlite", "file:"+f.path)
		f.must(err)
		_, err = other.Exec(`DELETE FROM schema_migrations WHERE version > ?`, len(migrations))
		f.must(err)
		f.must(other.Close())
		f.s = open(root, f.path)
		f.archive = f.folderOf(f.account.ID, model.FolderArchive)
	}) {
		return
	}

	if !t.Run("held plain rows are sealed by the job, once", func(t *testing.T) {
		opened := f.upsert(f.inbox.ID, msg{uid: 10, subject: "Encrypted message"})[0]
		f.setBody(opened, []byte("x"), BodyFacts{Read: true, Protected: true, Decrypted: true, Subject: "Inner budget",
			Preview: "Secret preview", IndexText: "the zebrafinch budget"})
		draft, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
			Body: []byte("Subject: Quokka\r\n\r\nThe numbat text"), Facts: BodyFacts{Read: true, IndexText: "The numbat text"},
			Protection: encrypting(), Then: model.ActionSaveDraft})
		f.must(err)
		plain := f.upsert(f.inbox.ID, msg{uid: 11, subject: "Plain wombat"})[0]
		f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
		sealed := 0
		for n := 1; n > 0; {
			n, err = f.s.SealHeld(ctx, 1)
			f.must(err)
			sealed += n
		}
		if sealed != 2 {
			t.Fatalf("%d rows sealed, want the opened message and the draft", sealed)
		}
		for _, w := range []string{"zebrafinch", "inner", "numbat", "quokka"} {
			if f.indexHolds(w) || f.fileHolds(w) {
				t.Fatalf("%q held plain", w)
			}
		}
		if got := f.stored(plain); got.sealedSubject != nil || got.subject != "Plain wombat" {
			t.Fatalf("plain mail touched: %+v", got)
		}
		if body, err := f.s.Body(ctx, draft); err != nil || !bytes.Contains(body, []byte("numbat")) {
			t.Fatalf("the draft reads %q %v", body, err)
		}
		if n, err := f.s.SealHeld(ctx, 10); err != nil || n != 0 {
			t.Fatalf("sealing again sealed %d rows: %v", n, err)
		}
		id = opened
	}) {
		return
	}

	if !t.Run("a store closed and opened again with the key lost reads sealed rows as missing, and crashes on none", func(t *testing.T) {
		f.must(f.s.Close())
		f.s = open(root, f.path)
		f.s.SetSealer(&fakeSealer{key: 7, indexes: true, broken: true})
		m, ok := f.message(id)
		if !ok || m.Subject == "Inner budget" || bytes.Contains([]byte(m.Subject), sealedMark) {
			t.Fatalf("shown %q", m.Subject)
		}
		for _, row := range f.list(allInboxes) {
			if bytes.Contains([]byte(row.Subject), sealedMark) || bytes.Contains([]byte(row.Preview), sealedMark) {
				t.Fatalf("a sealed value is shown: %q", row.Subject)
			}
		}
		f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
		if m, _ := f.message(id); m.Subject != "Inner budget" {
			t.Fatalf("the key back: %q", m.Subject)
		}
	}) {
		return
	}

	t.Run("the log is checkpointed as writes go by, and emptied", func(t *testing.T) {
		f.s.checkpointEvery = 5
		f.s.walLimit = 1 << 40
		ids := f.upsert(f.inbox.ID, manyMsgs(100, 12)...)
		before := f.s.checkpoints.Load()
		for _, one := range ids {
			f.must(f.s.UpdateFlags(ctx, one, true, false))
		}
		if ran := f.s.checkpoints.Load() - before; ran < 2 {
			t.Fatalf("%d checkpoints in %d writes, want one every 5", ran, len(ids))
		}
		if size := walSize(t, f.path); size > 1<<20 {
			t.Fatalf("the log is %d bytes after the checkpoints", size)
		}
	})
}
