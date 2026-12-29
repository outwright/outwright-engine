// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// Folders the owner makes, renames, moves and deletes, as Sources/OutwrightStore/
// MailStore+FolderEdits.swift: changed here at once and queued for the server with the account's
// other changes, in order: one made while another waits goes after it.

var (
	// ErrFolderName is a name that can't be a folder's: empty, holding the delimiter or a control
	// character, or with white space around its wire form.
	ErrFolderName = errors.New("store: the folder name is not allowed")
	// ErrFolderTaken is a name a folder beside it already has.
	ErrFolderTaken = errors.New("store: a folder there has that name")
	// ErrFolderProtected is the Inbox or a folder the app relies on (Sent, Drafts, Trash, Junk,
	// Archive), or one with such a folder under it.
	ErrFolderProtected = errors.New("store: the folder is one the app relies on")
	// ErrFolderParent is a parent the folder can't go under: itself, a folder under it, or another
	// account's.
	ErrFolderParent = errors.New("store: the folder can't go there")
)

func init() {
	ours = append(ours, ErrFolderName, ErrFolderTaken, ErrFolderProtected, ErrFolderParent)
}

// CreateFolder makes a folder under parent, or at the top under prefix (the account's personal
// namespace); name is what the owner typed, wire the same name as the server writes it (modified
// UTF-7). The folder is made here at once (UIDVALIDITY 0, not on the server yet) and its create
// queued.
func (s *Store) CreateFolder(ctx context.Context, account model.AccountID, name, wire string, parent *model.FolderID, prefix string) (model.Folder, error) {
	var id int64
	err := s.write(ctx, "create folder", func(tx execer) error {
		base, delimiter, err := place(ctx, tx, account, parent, prefix)
		if err != nil {
			return err
		}
		shown, err := checkedName(name, wire, delimiter)
		if err != nil {
			return err
		}
		path := base + wire
		if err := refuseTaken(ctx, tx, account, path); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO folder (account, path, name, kind, uid_validity, is_favorite, delimiter)
			VALUES (?, ?, ?, ?, 0, 0, ?)`, string(account), path, shown, string(model.FolderOther), delimiter)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return queueFolder(ctx, tx, model.CreateFolder(model.FolderID(id)), account)
	})
	if err != nil {
		return model.Folder{}, err
	}
	return s.Folder(ctx, model.FolderID(id))
}

// RenameFolder renames a folder, or moves it under parent (nil: the top, under prefix); its
// subfolders and messages go with it, and it keeps its id and favourite mark. A move passes the
// folder's own name and wire name.
func (s *Store) RenameFolder(ctx context.Context, id model.FolderID, name, wire string, parent *model.FolderID, prefix string) (model.Folder, error) {
	err := s.write(ctx, "rename folder", func(tx execer) error {
		f, err := editable(ctx, tx, id)
		if err != nil {
			return err
		}
		if parent != nil {
			tree, err := subtree(ctx, tx, f)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(tree, func(t model.Folder) bool { return t.ID == *parent }) {
				return ErrFolderParent
			}
		}
		base, delimiter, err := place(ctx, tx, f.Account, parent, prefix)
		if err != nil {
			return err
		}
		// A move keeps the server's own name as it is: only a new name is checked.
		kept := f.Path
		if f.Delimiter != "" {
			kept = f.Path[strings.LastIndex(f.Path, f.Delimiter)+len(f.Delimiter):]
		}
		shown := name
		if wire != kept || strings.Contains(wire, delimiter) {
			if shown, err = checkedName(name, wire, delimiter); err != nil {
				return err
			}
		}
		path := base + wire
		if path == f.Path {
			return nil
		}
		if err := refuseTaken(ctx, tx, f.Account, path); err != nil {
			return err
		}
		if err := repath(ctx, tx, f, path, delimiter); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE folder SET name = ? WHERE id = ?`, shown, int64(id)); err != nil {
			return err
		}
		return queueFolder(ctx, tx, model.RenameFolder(id, f.Path, path), f.Account)
	})
	if err != nil {
		return model.Folder{}, err
	}
	return s.Folder(ctx, id)
}

// DeleteFolder deletes a folder with its subfolders and the messages in them, and every change
// queued for those messages; the delete is queued, naming every folder it takes.
func (s *Store) DeleteFolder(ctx context.Context, id model.FolderID) error {
	if err := s.dropTreeMail(ctx, id); err != nil {
		return err
	}
	return s.write(ctx, "delete folder", func(tx execer) error {
		f, err := editable(ctx, tx, id)
		if err != nil {
			return err
		}
		tree, err := subtree(ctx, tx, f)
		if err != nil {
			return err
		}
		paths := make([]model.FolderPath, 0, len(tree))
		for _, t := range tree {
			if err := dropActionsOnMailIn(ctx, tx, t.ID); err != nil {
				return err
			}
			// The messages go with the folder (ON DELETE CASCADE), their search rows with them.
			if _, err := tx.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, int64(t.ID)); err != nil {
				return err
			}
			paths = append(paths, model.FolderPath{ID: t.ID, Path: t.Path, IsFavorite: t.IsFavorite, UIDValidity: t.UIDValidity})
		}
		return queueFolder(ctx, tx, model.DeleteFolder(id, paths), f.Account)
	})
}

// dropTreeMail is the bulk of DeleteFolder, before it: the messages of the folder and its
// subfolders go in groups, each with the changes queued for it, so the folders go after in one
// short write. A folder DeleteFolder refuses keeps its mail.
func (s *Store) dropTreeMail(ctx context.Context, id model.FolderID) error {
	f, err := editable(ctx, s.readDB(ctx), id)
	if err != nil {
		return err
	}
	tree, err := subtree(ctx, s.readDB(ctx), f)
	if err != nil {
		return wrap("delete folder", err)
	}
	for _, t := range tree {
		err := s.inPages(ctx, "delete folder", `SELECT id FROM message WHERE folder = ?`, []any{int64(t.ID)}, func(tx execer, ids []int64) error {
			part := jsonOf(ids)
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE json_extract(action, '$.message') IN
				(SELECT m.id FROM message m WHERE m.id IN (SELECT value FROM json_each(?2)) AND m.folder = ?1)`, int64(t.ID), part); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT value FROM json_each(?2)) AND folder = ?1`, int64(t.ID), part)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// FolderRefusal is a folder change of an account its server refused, or that was given up, and
// undone here, kept until the owner has seen it.
type FolderRefusal struct {
	// Change is the refused change's queue id, which names the refusal.
	Change  int64
	Account model.AccountID
	// Name is the folder's name as the change gave it (the new name of a rename).
	Name string
	// GaveUp: the change never reached the server, rather than the server refusing it.
	GaveUp bool
}

// completeRefused completes a refused folder change and keeps its refusal (nil: none), the
// account's newer refusal taking the older's place.
func completeRefused(ctx context.Context, tx execer, completing int64, told *FolderRefusal) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, completing); err != nil {
		return err
	}
	if told == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO folder_refusal (account, change, name, gave_up) VALUES (?, ?, ?, ?)`,
		string(told.Account), told.Change, told.Name, told.GaveUp)
	return err
}

// FolderRefusals is the refusals the owner has not seen, of the account ("": every account's), by
// account.
func (s *Store) FolderRefusals(ctx context.Context, account model.AccountID) ([]FolderRefusal, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT account, change, name, gave_up FROM folder_refusal
		WHERE ? = '' OR account = ? ORDER BY account`, string(account), string(account))
	if err != nil {
		return nil, wrap("folder refusals", err)
	}
	defer rows.Close()
	var out []FolderRefusal
	for rows.Next() {
		var r FolderRefusal
		var id string
		if err := rows.Scan(&id, &r.Change, &r.Name, &r.GaveUp); err != nil {
			return nil, wrap("folder refusals", err)
		}
		r.Account = model.AccountID(id)
		out = append(out, r)
	}
	return out, wrap("folder refusals", rows.Err())
}

// DismissFolderRefusal forgets the refusal of the change (the owner has seen it); false when no
// refusal is of it (seen already, or a newer one took its place).
func (s *Store) DismissFolderRefusal(ctx context.Context, change int64) (bool, error) {
	var gone bool
	err := s.write(ctx, "dismiss folder refusal", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM folder_refusal WHERE change = ?`, change)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		gone = n > 0
		return err
	})
	return gone, err
}

// FolderChangesWaiting is the accounts ("": of every account, else only that one) with a folder
// change waiting for the server.
func (s *Store) FolderChangesWaiting(ctx context.Context, account model.AccountID) ([]model.AccountID, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT account, action FROM pending_action
		WHERE json_extract(action, '$.kind') IN (?, ?, ?) AND (? = '' OR account = ?)`,
		string(model.ActionCreateFolder), string(model.ActionRenameFolder), string(model.ActionDeleteFolder),
		string(account), string(account))
	if err != nil {
		return nil, wrap("folder changes waiting", err)
	}
	defer rows.Close()
	var out []model.AccountID
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return nil, wrap("folder changes waiting", err)
		}
		a, err := model.DecodeAction(data)
		if err != nil || !a.IsFolderChange() || slices.Contains(out, model.AccountID(id)) {
			continue
		}
		out = append(out, model.AccountID(id))
	}
	slices.Sort(out)
	return out, wrap("folder changes waiting", rows.Err())
}

// UndoFolderCreate takes back a folder made here that the server refused: every message moved
// into it goes back where it was, its move no longer queued, and the folder goes. completing is
// the refused change's queue id, done with in the same step (0: none); told is the refusal kept
// for the owner in the same step (nil: none).
func (s *Store) UndoFolderCreate(ctx context.Context, id model.FolderID, completing int64, told *FolderRefusal) error {
	return s.write(ctx, "undo folder create", func(tx execer) error {
		if err := completeRefused(ctx, tx, completing, told); err != nil {
			return err
		}
		if err := repointQueued(ctx, tx, id); err != nil {
			return err
		}
		queued, err := queuedActions(ctx, tx, "ORDER BY id DESC")
		if err != nil {
			return err
		}
		// Newest first: a message filed in more than once goes back to where its last move took it from.
		for _, q := range queued {
			if q.action.Kind != model.ActionMoveTo || q.action.ToFolder != id {
				continue
			}
			if q.source.Valid {
				var held int64
				switch err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE id = ?`, q.source.Int64).Scan(&held); {
				case err == nil:
					if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ?, uid = ? WHERE id = ? AND folder = ?`,
						q.source.Int64, q.uid, int64(q.action.Message), int64(id)); err != nil {
						return err
					}
				case !errors.Is(err, sql.ErrNoRows):
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, q.id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM folder WHERE id = ?`, int64(id))
		return err
	})
}

// UndoFolderRename takes back a rename the server refused: the folder and its subfolders take
// their paths back (from), and the folder its old name. completing and told are as
// UndoFolderCreate's.
func (s *Store) UndoFolderRename(ctx context.Context, id model.FolderID, from, to, name string, completing int64, told *FolderRefusal) error {
	return s.write(ctx, "undo folder rename", func(tx execer) error {
		if err := completeRefused(ctx, tx, completing, told); err != nil {
			return err
		}
		f, err := folderIn(ctx, tx, id)
		if errors.Is(err, ErrNoSuchFolder) || err == nil && f.Path != to {
			return nil
		}
		if err != nil {
			return err
		}
		if err := repath(ctx, tx, f, from, f.Delimiter); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE folder SET name = ? WHERE id = ?`, name, int64(id))
		return err
	})
}

// RestoreFolders brings back folders a delete the server refused took away, under their own ids
// (so a change still queued for mail in them finds them) and names (by id; the last part of the
// path for one without), and completes the delete (completing), keeping told as
// UndoFolderCreate does. A folder whose id or path is taken again is left out.
func (s *Store) RestoreFolders(ctx context.Context, account model.AccountID, folders []model.FolderPath, names map[model.FolderID]string,
	completing int64, told *FolderRefusal) error {
	return s.write(ctx, "restore folders", func(tx execer) error {
		if err := completeRefused(ctx, tx, completing, told); err != nil {
			return err
		}
		delimiter, err := accountDelimiter(ctx, tx, account)
		if err != nil {
			return err
		}
		for _, f := range folders {
			// Its path taken meanwhile (a folder sync found the server's own there): what waits on
			// it goes to that folder.
			var taken int64
			switch err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ? AND path = ? AND id != ?`,
				string(account), f.Path, int64(f.ID)).Scan(&taken); {
			case err == nil:
				if err := redirectQueued(ctx, tx, f.ID, model.FolderID(taken)); err != nil {
					return err
				}
				continue
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			name := names[f.ID]
			if name == "" {
				name = f.Path
				if i := strings.LastIndex(f.Path, delimiter); i >= 0 {
					name = f.Path[i+len(delimiter):]
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO folder (id, account, path, name, kind, uid_validity, is_favorite, delimiter)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, int64(f.ID), string(account), f.Path, name, string(model.FolderOther),
				int64(f.UIDValidity), f.IsFavorite, delimiter); err != nil {
				return err
			}
		}
		return nil
	})
}

// redirectQueued has every change queued for folder from (acting in it, or moving into it) act on
// folder to.
func redirectQueued(ctx context.Context, tx execer, from, to model.FolderID) error {
	if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_folder = ? WHERE source_folder = ?`, int64(to), int64(from)); err != nil {
		return err
	}
	queued, err := queuedActions(ctx, tx, "ORDER BY id")
	if err != nil {
		return err
	}
	for _, q := range queued {
		if q.action.Kind != model.ActionMoveTo || q.action.ToFolder != from {
			continue
		}
		a := q.action // kept whole: its report goes too
		a.ToFolder = to
		data, err := encodeAction(a)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET action = ? WHERE id = ?`, data, q.id); err != nil {
			return err
		}
	}
	return nil
}

// queuedAction is one row of the queue, read for the folder edits.
type queuedAction struct {
	id      int64
	account model.AccountID
	action  model.Action
	source  sql.NullInt64
	uid     int64
}

// queuedActions is every queued change that reads, in the order given (an ORDER BY).
func queuedActions(ctx context.Context, tx execer, order string) ([]queuedAction, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, account, action, source_folder, source_uid FROM pending_action `+order)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []queuedAction
	for rows.Next() {
		var (
			q       queuedAction
			account string
			data    []byte
		)
		if err := rows.Scan(&q.id, &account, &data, &q.source, &q.uid); err != nil {
			return nil, err
		}
		a, err := model.DecodeAction(data)
		if err != nil {
			continue
		}
		q.account, q.action = model.AccountID(account), a
		out = append(out, q)
	}
	return out, rows.Err()
}

// repointQueued, for a folder made here the server refused: the changes queued for messages
// filed into it act where each message really is, oldest first, each against where the message
// was at that point.
func repointQueued(ctx context.Context, tx execer, id model.FolderID) error {
	type place struct{ folder, uid int64 }
	origins, rescued := map[model.MessageID]place{}, map[model.MessageID]place{}
	queued, err := queuedActions(ctx, tx, "ORDER BY id")
	if err != nil {
		return err
	}
	for _, q := range queued {
		target := q.action.Target()
		if q.action.IsFolderChange() || target == 0 {
			continue
		}
		from := q.source
		origin, filedFrom := origins[target]
		var originKind string
		if filedFrom {
			if err := tx.QueryRowContext(ctx, `SELECT kind FROM folder WHERE id = ?`, origin.folder).Scan(&originKind); err != nil &&
				!errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		back, wasRescued := rescued[target]
		switch {
		case from.Valid && from.Int64 == int64(id) && filedFrom && q.action.Kind == model.ActionDelete && originKind == string(model.FolderTrash):
			// Deleted from the folder after being taken out of Trash: on the server it never left
			// Trash, and deleting it there would be for good. It stays in Trash.
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, q.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ?, uid = ? WHERE id = ?`, origin.folder, origin.uid, int64(target)); err != nil {
				return err
			}
			rescued[target] = origin
		case wasRescued && from.Valid && from.Int64 == back.folder && q.uid == 0:
			// A change queued for it in Trash afterwards finds it by its uid there.
			if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_uid = ? WHERE id = ?`, back.uid, q.id); err != nil {
				return err
			}
		case from.Valid && from.Int64 == int64(id) && filedFrom:
			if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_folder = ?, source_uid = ? WHERE id = ?`,
				origin.folder, origin.uid, q.id); err != nil {
				return err
			}
		case q.action.Kind == model.ActionMoveTo && q.action.ToFolder == id && from.Valid:
			origins[target] = place{from.Int64, q.uid}
		}
	}
	return nil
}

func folderIn(ctx context.Context, tx execer, id model.FolderID) (model.Folder, error) {
	f, filled, err := scanFolder(tx.QueryRowContext(ctx, `SELECT `+folderColumns+` FROM `+folderFrom+` WHERE f.id = ?`, int64(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Folder{}, ErrNoSuchFolder
	}
	if err != nil {
		return model.Folder{}, err
	}
	one := []model.Folder{f}
	err = recountUnfilled(ctx, tx, one, []bool{filled})
	return one[0], err
}

// editable is a folder the owner may rename, move or delete: neither it nor a folder under it is
// one the app relies on.
func editable(ctx context.Context, tx execer, id model.FolderID) (model.Folder, error) {
	f, err := folderIn(ctx, tx, id)
	if err != nil {
		return model.Folder{}, err
	}
	tree, err := subtree(ctx, tx, f)
	if err != nil {
		return model.Folder{}, err
	}
	if slices.ContainsFunc(tree, func(t model.Folder) bool { return t.Kind != model.FolderOther }) {
		return model.Folder{}, ErrFolderProtected
	}
	return f, nil
}

// subtree is the folder and every folder under it, the folder first, the others by path.
func subtree(ctx context.Context, tx execer, f model.Folder) ([]model.Folder, error) {
	if f.Delimiter == "" {
		return []model.Folder{f}, nil
	}
	start := f.Path + f.Delimiter
	rows, err := tx.QueryContext(ctx, `SELECT `+folderColumns+` FROM `+folderFrom+` WHERE f.account = ? AND substr(f.path, 1, ?) = ?
		ORDER BY f.path`, string(f.Account), utf8.RuneCountInString(start), start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tree, filled := []model.Folder{f}, []bool{true}
	for rows.Next() {
		under, done, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		tree, filled = append(tree, under), append(filled, done)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return tree, recountUnfilled(ctx, tx, tree, filled)
}

// place is where a new name goes: under parent's path with its delimiter, or at the top under
// prefix with the account's delimiter.
func place(ctx context.Context, tx execer, account model.AccountID, parent *model.FolderID, prefix string) (base, delimiter string, err error) {
	if parent == nil {
		d, err := accountDelimiter(ctx, tx, account)
		return prefix, d, err
	}
	p, err := folderIn(ctx, tx, *parent)
	if errors.Is(err, ErrNoSuchFolder) || err == nil && p.Account != account {
		return "", "", ErrFolderParent
	}
	if err != nil {
		return "", "", err
	}
	d := p.Delimiter
	if d == "" {
		if d, err = accountDelimiter(ctx, tx, account); err != nil {
			return "", "", err
		}
	}
	return p.Path + d, d, nil
}

// accountDelimiter is the Inbox's delimiter, else any folder's, else `/`.
func accountDelimiter(ctx context.Context, tx execer, account model.AccountID) (string, error) {
	var d string
	err := tx.QueryRowContext(ctx, `SELECT delimiter FROM folder WHERE account = ? AND delimiter != ''
		ORDER BY kind = 'inbox' DESC, id LIMIT 1`, string(account)).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return "/", nil
	}
	return d, err
}

// checkedName is the name trimmed, when it can be a folder's. The delimiter may not be in its
// wire form, the path's segment: a protocol whose wire form escapes it (Graph's) allows it in a
// name, one that writes it as it is (IMAP) does not.
func checkedName(name, wire, delimiter string) (string, error) {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "", wire == "", wire != strings.TrimSpace(wire), strings.Contains(wire, delimiter),
		strings.ContainsFunc(trimmed, unicode.IsControl), strings.ContainsFunc(wire, unicode.IsControl):
		return "", ErrFolderName
	}
	return trimmed, nil
}

// refuseTaken refuses a path a folder of the account has (the Inbox in any letters).
func refuseTaken(ctx context.Context, tx execer, account model.AccountID, path string) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ?
		AND (path = ? OR (upper(?) = 'INBOX' AND upper(path) = 'INBOX'))`, string(account), path, path).Scan(&id)
	switch {
	case err == nil:
		return ErrFolderTaken
	case errors.Is(err, sql.ErrNoRows):
		return nil
	}
	return err
}

// repath gives the folder path, and each folder under it the same start.
func repath(ctx context.Context, tx execer, f model.Folder, path, delimiter string) error {
	if f.Delimiter != "" {
		start := f.Path + f.Delimiter
		n := utf8.RuneCountInString(start)
		if _, err := tx.ExecContext(ctx, `UPDATE folder SET path = ? || substr(path, ?) WHERE account = ? AND substr(path, 1, ?) = ?`,
			path+f.Delimiter, n+1, string(f.Account), n, start); err != nil {
			return err
		}
	}
	if delimiter == "" {
		delimiter = f.Delimiter
	}
	_, err := tx.ExecContext(ctx, `UPDATE folder SET path = ?, delimiter = ? WHERE id = ?`, path, delimiter, int64(f.ID))
	return err
}

// dropActionsOnMailIn removes every queued change to a message in the folder.
func dropActionsOnMailIn(ctx context.Context, tx execer, folder model.FolderID) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM message WHERE folder = ?`, int64(folder))
	if err != nil {
		return err
	}
	held := map[model.MessageID]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		held[model.MessageID(id)] = true
	}
	rows.Close()
	if len(held) == 0 {
		return nil
	}
	queued, err := queuedActions(ctx, tx, "ORDER BY id")
	if err != nil {
		return err
	}
	for _, q := range queued {
		if held[q.action.Target()] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, q.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// queueFolder queues a folder change, its folder as its source and uid 0.
func queueFolder(ctx context.Context, tx execer, a model.Action, account model.AccountID) error {
	data, err := encodeAction(a)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pending_action (account, action, source_folder, source_uid, queued_at)
		VALUES (?, ?, ?, 0, ?)`, string(account), data, int64(a.Folder), time.Now().UnixNano())
	return err
}
