// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// maxFolders is the most folders an account's list holds.
const maxFolders = 10_000

// folderColumns are a folder's columns read from folderFrom: its unread counter and whether its
// account's conversations are filled (the counter is right only then).
const folderColumns = `f.id, f.account, f.path, f.name, f.kind, f.uid_validity, f.highest_modseq, f.is_favorite, f.delimiter,
	f.unread_count, ` + filledColumn

// folderFrom is the folder f with its account's fill, for folderColumns.
const folderFrom = `folder f` + fillJoin

// ReplaceFolders makes the account's folders the ones given, matched by path: a known path keeps
// its id, its messages, its favourite mark and its sync state; a new one gets an id and the mark
// given; a path no longer given is removed with its messages, unless it holds something the server
// has not got (an unnumbered row) or a change still queued from it. The ids given are ignored.
func (s *Store) ReplaceFolders(ctx context.Context, account model.AccountID, given []model.Folder) error {
	if len(given) > maxFolders {
		given = given[:maxFolders]
	}
	if err := s.dropGoneFolders(ctx, account, given); err != nil {
		return err
	}
	// A folder whose kind changed may start a fill again (people.go).
	defer s.wantUpkeep()
	return s.write(ctx, "replace folders", func(tx execer) error {
		if err := stillMailbox(ctx, tx, string(account)); err != nil {
			return err
		}
		keep := make(map[string]bool, len(given))
		for _, f := range given {
			kind := f.Kind
			if !kind.Valid() {
				kind = model.FolderOther
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO folder (account, path, name, kind, uid_validity, is_favorite, delimiter)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (account, path) DO UPDATE SET name = excluded.name, kind = excluded.kind,
					uid_validity = excluded.uid_validity, delimiter = excluded.delimiter`,
				string(account), f.Path, f.Name, string(kind), int64(f.UIDValidity), f.IsFavorite, f.Delimiter)
			if err != nil {
				return err
			}
			keep[f.Path] = true
		}
		rows, err := tx.QueryContext(ctx, `SELECT f.id, f.path FROM folder f WHERE f.account = ?
			AND NOT EXISTS (SELECT 1 FROM message m WHERE m.folder = f.id AND m.uid = 0)
			AND NOT EXISTS (SELECT 1 FROM pending_action p WHERE p.source_folder = f.id)`, string(account))
		if err != nil {
			return err
		}
		var gone []int64
		for rows.Next() {
			var id int64
			var path string
			if err := rows.Scan(&id, &path); err != nil {
				rows.Close()
				return err
			}
			if !keep[path] {
				gone = append(gone, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// goneFolder is a folder ReplaceFolders removes, with its messages, while it holds nothing the
// server has not got: no unnumbered row and no change queued from it (?1 the folder).
const goneFolder = `NOT EXISTS (SELECT 1 FROM message m WHERE m.folder = ?1 AND m.uid = 0)
	AND NOT EXISTS (SELECT 1 FROM pending_action p WHERE p.source_folder = ?1)`

// dropGoneFolders is ReplaceFolders' removal of the messages of the account's folders not given,
// in groups, before the folders themselves go: each group only while the folder is still one to
// remove (goneFolder).
func (s *Store) dropGoneFolders(ctx context.Context, account model.AccountID, given []model.Folder) error {
	held, err := s.Folders(ctx, account)
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(given))
	for _, f := range given {
		keep[f.Path] = true
	}
	for _, f := range held {
		if keep[f.Path] {
			continue
		}
		err := s.inPages(ctx, "replace folders", `SELECT id FROM message WHERE folder = ? AND uid > 0`, []any{int64(f.ID)},
			func(tx execer, ids []int64) error {
				if err := stillMailbox(ctx, tx, string(account)); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT value FROM json_each(?2)) AND folder = ?1
					AND uid > 0 AND `+goneFolder, int64(f.ID), jsonOf(ids))
				return err
			})
		if err != nil {
			return err
		}
	}
	return nil
}

// Folders is the account's folders, each with its unread count, in the order they were made.
func (s *Store) Folders(ctx context.Context, account model.AccountID) ([]model.Folder, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+folderColumns+` FROM `+folderFrom+` WHERE f.account = ? ORDER BY f.id LIMIT ?`,
		string(account), maxFolders)
	if err != nil {
		return nil, wrap("folders", err)
	}
	defer rows.Close()
	var out []model.Folder
	var filled []bool
	for rows.Next() {
		f, done, err := scanFolder(rows)
		if err != nil {
			return nil, wrap("folders", err)
		}
		out, filled = append(out, f), append(filled, done)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("folders", err)
	}
	rows.Close()
	return out, wrap("folders", recountUnfilled(ctx, s.readDB(ctx), out, filled))
}

// recountUnfilled counts the unread mail of each folder whose conversations are not filled yet,
// whose counter is not right until they are.
func recountUnfilled(ctx context.Context, q execer, folders []model.Folder, filled []bool) error {
	for i := range folders {
		if i < len(filled) && filled[i] {
			continue
		}
		n, err := unreadToday(ctx, q, folders[i].ID, false)
		if err != nil {
			return err
		}
		folders[i].Unread = n
	}
	return nil
}

// Folder is one folder; ErrNoSuchFolder when there is none.
func (s *Store) Folder(ctx context.Context, id model.FolderID) (model.Folder, error) {
	f, filled, err := scanFolder(s.readDB(ctx).QueryRowContext(ctx, `SELECT `+folderColumns+` FROM `+folderFrom+` WHERE f.id = ?`, int64(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Folder{}, ErrNoSuchFolder
	}
	if err != nil {
		return model.Folder{}, wrap("folder", err)
	}
	one := []model.Folder{f}
	err = recountUnfilled(ctx, s.readDB(ctx), one, []bool{filled})
	return one[0], wrap("folder", err)
}

type scanner interface{ Scan(dest ...any) error }

// scanFolder reads a folder row of folderColumns, and whether its unread counter is right (its
// account's conversations filled); a value the store never writes reads as its default.
func scanFolder(r scanner) (model.Folder, bool, error) {
	var (
		f                      model.Folder
		id, validity           int64
		modseq                 sql.NullInt64
		account, kind          string
		favorite, unread, done int64
	)
	if err := r.Scan(&id, &account, &f.Path, &f.Name, &kind, &validity, &modseq, &favorite, &f.Delimiter, &unread, &done); err != nil {
		return model.Folder{}, false, err
	}
	f.ID, f.Account, f.Kind = model.FolderID(id), model.AccountID(account), model.FolderKind(kind)
	if !f.Kind.Valid() {
		f.Kind = model.FolderOther
	}
	f.UIDValidity = uint32Of(validity)
	if modseq.Valid {
		f.HighestModSeq = uint64(modseq.Int64) // stored by bit pattern
	}
	f.IsFavorite = favorite != 0
	f.Unread = int(max(0, unread))
	return f, done != 0, nil
}

// uint32Of is a stored uid or UIDVALIDITY, 0 when it is out of range.
func uint32Of(v int64) uint32 {
	if v < 0 || v > 1<<32-1 {
		return 0
	}
	return uint32(v)
}

// SetFavorite makes one folder a favourite or not; nothing else of it changes.
func (s *Store) SetFavorite(ctx context.Context, folder model.FolderID, favorite bool) error {
	res, err := s.exec(ctx, `UPDATE folder SET is_favorite = ? WHERE id = ?`, favorite, int64(folder))
	return wrap("set favorite", changed(res, err, ErrNoSuchFolder))
}

// changed is err, or missing when the statement changed no row.
func changed(res sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return missing
	}
	return nil
}

// SetFolderState records where the folder is in step with the server: its UIDVALIDITY and its
// HIGHESTMODSEQ as of the last reconcile written, 0 when the next sync must reconcile in full.
func (s *Store) SetFolderState(ctx context.Context, folder model.FolderID, uidValidity uint32, highestModSeq uint64) error {
	var modseq any
	if highestModSeq != 0 {
		modseq = int64(highestModSeq) // by bit pattern
	}
	res, err := s.exec(ctx, `UPDATE folder SET uid_validity = ?, highest_modseq = ? WHERE id = ?`,
		int64(uidValidity), modseq, int64(folder))
	return wrap("set folder state", changed(res, err, ErrNoSuchFolder))
}

// AdoptUIDValidity numbers a folder not opened here yet (its uid validity 0) as the server does,
// with no sync state, and answers whether it did: a folder a sync numbered meanwhile keeps its
// numbering and mod-sequence.
func (s *Store) AdoptUIDValidity(ctx context.Context, folder model.FolderID, uidValidity uint32) (bool, error) {
	res, err := s.exec(ctx, `UPDATE folder SET uid_validity = ? WHERE id = ? AND uid_validity = 0`,
		int64(uidValidity), int64(folder))
	if err != nil {
		return false, wrap("adopt uid validity", err)
	}
	n, err := res.RowsAffected()
	return n > 0, wrap("adopt uid validity", err)
}

// ForgetHighestModSeq makes the folder holding message reconcile in full next time (a flag
// change here the server never took).
func (s *Store) ForgetHighestModSeq(ctx context.Context, message model.MessageID) error {
	_, err := s.exec(ctx, `UPDATE folder SET highest_modseq = NULL
		WHERE id = (SELECT folder FROM message WHERE id = ?)`, int64(message))
	return wrap("forget modseq", err)
}

// HeldSince is the time back to which the folder's mail is held, once older mail was fetched past
// the sync window; zero while only the window is.
func (s *Store) HeldSince(ctx context.Context, folder model.FolderID) (time.Time, error) {
	var at sql.NullInt64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT held_since FROM folder WHERE id = ?`, int64(folder)).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNoSuchFolder
	}
	if err != nil || !at.Valid {
		return time.Time{}, wrap("held since", err)
	}
	return time.Unix(0, at.Int64).UTC(), nil
}

// SetHeldSince records how far back the folder's mail is held; zero forgets it.
func (s *Store) SetHeldSince(ctx context.Context, folder model.FolderID, at time.Time) error {
	var v any
	if !at.IsZero() {
		v = at.UnixNano()
	}
	res, err := s.exec(ctx, `UPDATE folder SET held_since = ? WHERE id = ?`, v, int64(folder))
	return wrap("set held since", changed(res, err, ErrNoSuchFolder))
}

// DropFolderMessages is for a folder the server renumbered (a new UIDVALIDITY): everything held
// from it is dropped and it takes uidValidity, with no sync state. What the server never numbered
// (an unsaved draft, a move not yet settled) is kept, and changes queued from the folder forget
// the uid they were queued with, which may now name another message. A draft queued to be sent or
// saved is the owner's writing, held only here until it goes: it stays, unnumbered, and the next
// sync finds it again by its Message-ID.
func (s *Store) DropFolderMessages(ctx context.Context, folder model.FolderID, uidValidity uint32) error {
	if _, err := s.dropNumbered(ctx, "drop folder messages", folder, nil); err != nil {
		return err
	}
	return s.write(ctx, "drop folder messages", func(tx execer) error {
		var account string
		if err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account); err != nil {
			return ErrNoSuchFolder
		}
		return dropFolderRows(ctx, tx, account, folder, uidValidity)
	})
}

// DropFolderMessagesFrom is DropFolderMessages for a renumbering seen outside the account's turn
// (a search): the folder is dropped only while it is still numbered was, in the same write, so a
// sync that renumbered it and brought its mail in meanwhile keeps what it brought. It answers
// whether the folder was dropped.
func (s *Store) DropFolderMessagesFrom(ctx context.Context, folder model.FolderID, was, uidValidity uint32) (bool, error) {
	if still, err := s.dropNumbered(ctx, "drop folder messages", folder, &was); err != nil || !still {
		return false, err
	}
	dropped := false
	err := s.write(ctx, "drop folder messages", func(tx execer) error {
		var account string
		var held int64
		if err := tx.QueryRowContext(ctx, `SELECT account, uid_validity FROM folder WHERE id = ?`, int64(folder)).Scan(&account, &held); err != nil {
			return ErrNoSuchFolder
		}
		if held != int64(was) {
			return nil
		}
		dropped = true
		return dropFolderRows(ctx, tx, account, folder, uidValidity)
	})
	return dropped && err == nil, err
}

// queuedDraftIDs are the drafts a send or a save queued for the account (?1) is writing, as SQL.
const queuedDraftIDs = `SELECT json_extract(p.action, '$.message') FROM pending_action p
	WHERE json_extract(p.action, '$.kind') IN ('send', 'saveDraft') AND p.account = ?1`

// dropNumbered is the bulk of dropFolderRows, before it: the folder's numbered rows, but for a
// draft a queued send or save is writing, go in groups, its sync state forgotten first, so that a
// stop between groups leaves it to be synced whole again. With was, only while the folder is still
// numbered *was; it answers whether it was (always, without was).
func (s *Store) dropNumbered(ctx context.Context, op string, folder model.FolderID, was *uint32) (bool, error) {
	// ?1 the account, ?2 the folder, ?3 was (or any number, unasked, without was), ?4 a group's ids.
	numbered, wasArg := ` AND ?3 IS NOT NULL`, int64(0)
	if was != nil {
		numbered, wasArg = ` AND uid_validity = ?3`, int64(*was)
	}
	var account string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNoSuchFolder
	}
	if err != nil {
		return false, wrap(op, err)
	}
	still := false
	err = s.write(ctx, op, func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE folder SET held_since = NULL, highest_modseq = NULL
			WHERE id = ?2 AND account = ?1`+numbered, account, int64(folder), wasArg)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		still = n > 0
		return err
	})
	if err != nil || !still {
		return false, err
	}
	err = s.inPages(ctx, op, `SELECT id FROM message WHERE folder = ? AND uid > 0`, []any{int64(folder)},
		func(tx execer, ids []int64) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT value FROM json_each(?4)) AND folder = ?2
				AND uid > 0 AND EXISTS (SELECT 1 FROM folder WHERE id = ?2`+numbered+`)
				AND id NOT IN (`+queuedDraftIDs+`)`, account, int64(folder), wasArg, jsonOf(ids))
			return err
		})
	return err == nil, err
}

// dropFolderRows is DropFolderMessages in a transaction: the folder's numbered rows go, it takes
// uidValidity with no sync state, and the uids changes were queued with are forgotten.
func dropFolderRows(ctx context.Context, tx execer, account string, folder model.FolderID, uidValidity uint32) error {
	res, err := tx.ExecContext(ctx, `UPDATE folder SET uid_validity = ?, held_since = NULL, highest_modseq = NULL
		WHERE id = ?`, int64(uidValidity), int64(folder))
	if err := changed(res, err, ErrNoSuchFolder); err != nil {
		return err
	}
	writing, err := queuedDrafts(ctx, tx, account)
	if err != nil {
		return err
	}
	for _, id := range writing {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET uid = 0 WHERE id = ? AND folder = ? AND message_id_header IS NOT NULL
			AND message_id_header != ''`, id, int64(folder)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE folder = ? AND uid > 0`, int64(folder)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pending_action SET source_uid = 0 WHERE source_folder = ?`, int64(folder))
	return err
}

// forgetMailbox is for an account that now signs in to another mailbox (another user name or IMAP
// host): every folder's numbers held mean nothing there, so each is dropped as a renumbered one is,
// its UIDVALIDITY forgotten too, and the next sync fetches it anew.
func forgetMailbox(ctx context.Context, tx execer, account model.AccountID) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM folder WHERE account = ? LIMIT ?`, string(account), maxRows)
	if err != nil {
		return err
	}
	var folders []model.FolderID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		folders = append(folders, model.FolderID(id))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range folders {
		if err := dropFolderRows(ctx, tx, string(account), f, 0); err != nil {
			return err
		}
	}
	// What JMAP numbered of the old mailbox (its Mailbox ids, states, Email ids) and what its server
	// offered mean nothing there either.
	if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_message WHERE folder IN (SELECT id FROM folder WHERE account = ?)`,
		string(account)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_folder WHERE account = ?`, string(account)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM account_setting WHERE account = ? AND key = ?`, string(account), SettingJMAPOffered)
	return err
}

// AdoptFolder makes a folder made here give way to the server's path, its messages and the
// changes waiting on it going along: into the account's folder at that path when there is one,
// else it takes that path.
func (s *Store) AdoptFolder(ctx context.Context, folder model.FolderID, path string) error {
	if err := s.adoptMessages(ctx, folder, path); err != nil {
		return err
	}
	return s.write(ctx, "adopt folder", func(tx execer) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchFolder
		}
		if err != nil {
			return err
		}
		var target int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ? AND path = ?`, account, path).Scan(&target)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, `UPDATE folder SET path = ? WHERE id = ?`, path, int64(folder))
			return err
		}
		if err != nil || target == int64(folder) {
			return err
		}
		// A Graph message both hold is the target's already; the others take their Graph ids along.
		if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT g.message FROM graph_message g
			WHERE g.folder = ? AND g.graph_id IN (SELECT graph_id FROM graph_message WHERE folder = ?))`,
			int64(folder), target); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ? WHERE folder = ?`, target, int64(folder)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE graph_message SET folder = ? WHERE folder = ?`, target, int64(folder)); err != nil {
			return err
		}
		if err := moveJMAPIDs(ctx, tx, model.FolderID(folder), model.FolderID(target)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_folder = ? WHERE source_folder = ?`, target, int64(folder)); err != nil {
			return err
		}
		// A move queued to the folder now goes to the one it gave way to.
		if err := retargetMoves(ctx, tx, account, folder, model.FolderID(target)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, int64(folder))
		return err
	})
}

// adoptMessages is the bulk of AdoptFolder, before it: the folder's messages go to the account's
// folder at path, when there is one, in groups, each message with its Graph and JMAP ids as
// AdoptFolder moves them.
func (s *Store) adoptMessages(ctx context.Context, folder model.FolderID, path string) error {
	var target int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT t.id FROM folder f JOIN folder t ON t.account = f.account AND t.path = ?
		WHERE f.id = ? AND t.id != f.id`, path, int64(folder)).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return wrap("adopt folder", err)
	}
	// ?1 the folder, ?2 the one it gives way to, ?3 a group's ids.
	steps := []string{
		`DELETE FROM message WHERE id IN (SELECT g.message FROM graph_message g WHERE g.message IN (SELECT value FROM json_each(?3))
			AND g.folder = ?1 AND g.graph_id IN (SELECT graph_id FROM graph_message WHERE folder = ?2))`,
		`UPDATE message SET folder = ?2 WHERE id IN (SELECT value FROM json_each(?3)) AND folder = ?1`,
		`UPDATE graph_message SET folder = ?2 WHERE message IN (SELECT value FROM json_each(?3)) AND folder = ?1`,
		`DELETE FROM jmap_message WHERE message IN (SELECT value FROM json_each(?3)) AND folder = ?1
			AND jmap_id IN (SELECT jmap_id FROM jmap_message WHERE folder = ?2)`,
		`UPDATE jmap_message SET folder = ?2 WHERE message IN (SELECT value FROM json_each(?3)) AND folder = ?1`,
	}
	return s.inPages(ctx, "adopt folder", `SELECT id FROM message WHERE folder = ?`, []any{int64(folder)}, func(tx execer, ids []int64) error {
		part := jsonOf(ids)
		for _, step := range steps {
			if _, err := tx.ExecContext(ctx, step, int64(folder), target, part); err != nil {
				return err
			}
		}
		return nil
	})
}

// RepathFolders gives the account's folders the paths moves names, all at once, none merged into
// another, with delimiter: folders that swap or shift paths keep their rows (the server renamed
// them). A folder not among them that holds one of the paths (one the server no longer has) gives
// way first (retire), and is in the answer with the rows it dropped and handed on.
func (s *Store) RepathFolders(ctx context.Context, account model.AccountID, moves map[model.FolderID]string, delimiter string) ([]RetiredFolder, error) {
	if len(moves) == 0 {
		return nil, nil
	}
	dropped, err := s.retireNumbered(ctx, account, moves)
	if err != nil {
		return nil, err
	}
	var retired []RetiredFolder
	err = s.write(ctx, "repath folders", func(tx execer) error {
		retired = nil
		for id := range moves {
			res, err := tx.ExecContext(ctx, `UPDATE folder SET path = ? WHERE id = ? AND account = ?`,
				fmt.Sprintf("\x00repath\x00%d", int64(id)), int64(id), string(account))
			if err := changed(res, err, ErrNoSuchFolder); err != nil {
				return err
			}
		}
		for id, path := range moves {
			var stale int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ? AND path = ?`, string(account), path).Scan(&stale)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				r, err := retire(ctx, tx, string(account), model.FolderID(stale), id, dropped[model.FolderID(stale)])
				if err != nil {
					return err
				}
				retired = append(retired, r)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE folder SET path = ?, delimiter = ? WHERE id = ?`, path, delimiter, int64(id)); err != nil {
				return err
			}
		}
		return nil
	})
	return retired, err
}

// retireNumbered is the bulk of retire, before RepathFolders: the numbered rows of each folder that
// gives way to one of moves go in groups, but for a draft a queued send or save is writing (which
// goes along as retire takes it); each folder's rows that went, with their threads as they stood.
func (s *Store) retireNumbered(ctx context.Context, account model.AccountID, moves map[model.FolderID]string) (map[model.FolderID]RetiredFolder, error) {
	out := map[model.FolderID]RetiredFolder{}
	for id, path := range moves {
		var stale int64
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ? AND path = ?`, string(account), path).Scan(&stale)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, wrap("repath folders", err)
		}
		if _, moving := moves[model.FolderID(stale)]; moving {
			continue
		}
		r := RetiredFolder{Folder: model.FolderID(stale), To: id}
		if r.Removed, err = s.allIDs(ctx, "repath folders", `SELECT id FROM message WHERE folder = ?2 AND uid > 0
			AND id NOT IN (`+queuedDraftIDs+`)`, string(account), stale); err != nil {
			return nil, err
		}
		if r.Threads, err = threadsLeaving(ctx, s.readDB(ctx), r.Removed); err != nil {
			return nil, err
		}
		err = s.inGroups(ctx, "repath folders", len(r.Removed), func(tx execer, from, to int) error {
			_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT value FROM json_each(?2)) AND folder = ?1 AND uid > 0`,
				stale, jsonOf(r.Removed[from:to]))
			return err
		})
		if err != nil {
			return nil, err
		}
		out[r.Folder] = r
	}
	return out, nil
}

// RetiredFolder is a folder that gave way to another taking its path: the rows it dropped, with
// their threads as they stood (ThreadsLeaving), and those it handed to To.
type RetiredFolder struct {
	Folder, To model.FolderID
	Removed    []model.MessageID
	Threads    []model.MessageID
	Moved      []model.MessageID
	// Replaced are To's rows that gave way to a moved row of the same Graph message, with their
	// threads as they stood.
	Replaced        []model.MessageID
	ReplacedThreads []model.MessageID
}

// retire has the folder stale give way to to. What the server never numbered in it, and a draft a
// queued send or save is writing (as DropFolderMessages keeps one), go to to with their Graph ids;
// its other numbered rows go, gone from the server with it. A row of to's with the Graph id of one
// that comes is the same message: it gives way to the one that comes, what the queue waits on, and
// its own queued changes go to that one. Its queued changes go to to.
//
// dropped is what retireNumbered dropped of stale before: its rows and threads come first in the
// answer.
func retire(ctx context.Context, tx execer, account string, stale, to model.FolderID, dropped RetiredFolder) (RetiredFolder, error) {
	out := RetiredFolder{Folder: stale, To: to}
	writing, err := queuedDrafts(ctx, tx, account)
	if err != nil {
		return out, err
	}
	for _, id := range writing {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET uid = 0 WHERE id = ? AND folder = ? AND message_id_header IS NOT NULL
			AND message_id_header != ''`, id, int64(stale)); err != nil {
			return out, err
		}
	}
	if out.Removed, err = messagesIn(ctx, tx, stale, `uid > 0`); err != nil {
		return out, err
	}
	if out.Threads, err = threadsLeaving(ctx, tx, out.Removed); err != nil {
		return out, err
	}
	out.Removed, out.Threads = append(dropped.Removed, out.Removed...), append(dropped.Threads, out.Threads...)
	slices.Sort(out.Threads)
	out.Threads = slices.Compact(out.Threads)
	if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE folder = ? AND uid > 0`, int64(stale)); err != nil {
		return out, err
	}
	if out.Moved, err = messagesIn(ctx, tx, stale, `1`); err != nil {
		return out, err
	}
	staying, err := sameGraphMessages(ctx, tx, stale, to)
	if err != nil {
		return out, err
	}
	for _, pair := range staying {
		out.Replaced = append(out.Replaced, pair[0])
	}
	if out.ReplacedThreads, err = threadsLeaving(ctx, tx, out.Replaced); err != nil {
		return out, err
	}
	for _, pair := range staying {
		if err := retargetMessage(ctx, tx, account, pair[0], pair[1]); err != nil {
			return out, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id = ?`, int64(pair[0])); err != nil {
			return out, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ? WHERE folder = ?`, int64(to), int64(stale)); err != nil {
		return out, err
	}
	// Their Graph ids go along.
	if _, err := tx.ExecContext(ctx, `UPDATE graph_message SET folder = ? WHERE folder = ?`, int64(to), int64(stale)); err != nil {
		return out, err
	}
	if err := moveJMAPIDs(ctx, tx, stale, to); err != nil {
		return out, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_folder = ?, source_uid = 0 WHERE source_folder = ?`,
		int64(to), int64(stale)); err != nil {
		return out, err
	}
	if err := retargetMoves(ctx, tx, account, stale, to); err != nil {
		return out, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, int64(stale))
	return out, err
}

// sameGraphMessages is to's rows that hold the Graph id a row of from holds, each with that row of
// from's, in the order of to's.
func sameGraphMessages(ctx context.Context, tx execer, from, to model.FolderID) ([][2]model.MessageID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.message, f.message FROM graph_message t JOIN graph_message f
		ON f.graph_id = t.graph_id WHERE t.folder = ? AND f.folder = ? ORDER BY t.message`, int64(to), int64(from))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]model.MessageID
	for rows.Next() {
		var gone, stays int64
		if err := rows.Scan(&gone, &stays); err != nil {
			return nil, err
		}
		out = append(out, [2]model.MessageID{model.MessageID(gone), model.MessageID(stays)})
	}
	return out, rows.Err()
}

// messagesIn is the folder's rows that where holds, in id order.
func messagesIn(ctx context.Context, tx execer, folder model.FolderID, where string) ([]model.MessageID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM message WHERE folder = ? AND `+where+` ORDER BY id`, int64(folder))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, model.MessageID(id))
	}
	return out, rows.Err()
}

// retargetMessage has the account's queued changes to the message from be to the message to; a
// change of a kind both have queued is queued once. When the two are the same change, the one
// tried (a send whose answer was lost keeps its guard against a second send), else the one queued
// first, stays; when they differ, to's own stays.
func retargetMessage(ctx context.Context, tx execer, account string, from, to model.MessageID) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, action, attempts > 0 OR answer_lost_at IS NOT NULL OR lost_since IS NOT NULL
		OR kept_drafts IS NOT NULL FROM pending_action WHERE account = ? ORDER BY id`, account)
	if err != nil {
		return err
	}
	type queued struct {
		id    int64
		as    string // the change as it is on to
		tried bool
		own   bool
	}
	byKind := map[model.ActionKind][]queued{}
	for rows.Next() {
		var (
			q    queued
			data string
		)
		if err := rows.Scan(&q.id, &data, &q.tried); err != nil {
			rows.Close()
			return err
		}
		a, err := model.DecodeAction([]byte(data))
		if err != nil || (a.Message != to && a.Message != from) {
			continue
		}
		q.own, a.Message = a.Message == to, to
		if q.as, err = encodeAction(a); err != nil {
			rows.Close()
			return err
		}
		byKind[a.Kind] = append(byKind[a.Kind], q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, all := range byKind {
		if !slices.ContainsFunc(all, func(q queued) bool { return q.own }) ||
			!slices.ContainsFunc(all, func(q queued) bool { return !q.own }) {
			continue
		}
		same := !slices.ContainsFunc(all, func(q queued) bool { return q.as != all[0].as })
		stays := int64(0)
		if same {
			stays = all[0].id
			if i := slices.IndexFunc(all, func(q queued) bool { return q.tried }); i >= 0 {
				stays = all[i].id
			}
		}
		for _, q := range all {
			if q.id == stays || (!same && q.own) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, q.id); err != nil {
				return err
			}
		}
	}
	return rewriteActions(ctx, tx, account, func(a model.Action) (model.Action, bool) {
		if a.Message != from {
			return a, false
		}
		a.Message = to
		return a, true
	})
}

func retargetMoves(ctx context.Context, tx execer, account string, from, to model.FolderID) error {
	return rewriteActions(ctx, tx, account, func(a model.Action) (model.Action, bool) {
		if a.Kind != model.ActionMoveTo || a.ToFolder != from {
			return a, false
		}
		a.ToFolder = to // its report goes too
		return a, true
	})
}

// rewriteActions has each of the account's queued changes that change rewrites be what it is
// rewritten to.
func rewriteActions(ctx context.Context, tx execer, account string, change func(model.Action) (model.Action, bool)) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, action FROM pending_action WHERE account = ?`, account)
	if err != nil {
		return err
	}
	moved := map[int64]model.Action{}
	for rows.Next() {
		var id int64
		var data string
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return err
		}
		if a, err := model.DecodeAction([]byte(data)); err == nil {
			if a, ok := change(a); ok {
				moved[id] = a
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, a := range moved {
		data, err := encodeAction(a)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET action = ? WHERE id = ?`, data, id); err != nil {
			return err
		}
	}
	return nil
}

// moveJMAPIDs gives the Email ids of from's rows, moved to to, to to: an Email to holds already
// keeps to's row's.
func moveJMAPIDs(ctx context.Context, tx execer, from, to model.FolderID) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_message WHERE folder = ? AND jmap_id IN
		(SELECT jmap_id FROM jmap_message WHERE folder = ?)`, int64(from), int64(to)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE jmap_message SET folder = ? WHERE folder = ?`, int64(to), int64(from))
	return err
}
