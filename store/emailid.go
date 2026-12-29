// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// OneCopyEach is ids, in order, without the rows another of the same mail stands for (the same
// email_id: oneCopy's rule, the copy outside the archive kept). A row that is gone stays out.
func (s *Store) OneCopyEach(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	out := make([]model.MessageID, 0, len(ids))
	seen := map[model.MessageID]bool{}
	for _, id := range ids {
		var kept int64
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COALESCE((SELECT k.id FROM message k JOIN folder fk ON fk.id = k.folder
			WHERE m.email_id != '' AND k.email_id != '' AND k.account = m.account AND k.email_id = m.email_id
			ORDER BY (fk.kind = 'archive'), k.id LIMIT 1), m.id) FROM message m WHERE m.id = ?`, int64(id)).Scan(&kept)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, wrap("one copy each", err)
		}
		if k := model.MessageID(kept); !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

// maxWithoutEmailID is the most uids UIDsWithoutEmailID answers at once.
const maxWithoutEmailID = 2000

// UIDsWithoutEmailID are the folder's numbered messages kept without their id across folders
// (kept before the server's ids were read, or written here: a draft, a sent mail), at most
// maxWithoutEmailID.
func (s *Store) UIDsWithoutEmailID(ctx context.Context, folder model.FolderID) ([]uint32, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT uid FROM message WHERE folder = ? AND uid > 0 AND email_id = ''
		ORDER BY uid LIMIT ?`, int64(folder), maxWithoutEmailID)
	if err != nil {
		return nil, wrap("uids without email id", err)
	}
	defer rows.Close()
	var out []uint32
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, wrap("uids without email id", err)
		}
		if uid > 0 && uid <= int64(^uint32(0)) {
			out = append(out, uint32(uid))
		}
	}
	return out, wrap("uids without email id", rows.Err())
}

// UnpairedFolder is a folder's numbered copies of found mail held without their id across folders.
type UnpairedFolder struct {
	Folder model.FolderID
	UIDs   []uint32
}

// UnpairedCopies are the copies the mail ids name could pair with once their ids across folders
// are read: the same account's numbered messages of the same Message-ID held without one (a mail
// sent or saved here, until its folder's sync reads it), by folder, at most maxWithoutEmailID. A
// mail named without an id of its own pairs with nothing. The Message-ID only chooses whose ids
// are read: the pairing is by the server's ids.
func (s *Store) UnpairedCopies(ctx context.Context, ids []model.MessageID) ([]UnpairedFolder, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT DISTINCT o.folder, o.uid FROM message m
		JOIN message o ON o.account = m.account AND o.message_id_header = m.message_id_header
		WHERE m.id IN (SELECT value FROM json_each(?)) AND m.email_id != '' AND m.message_id_header != ''
		AND o.id != m.id AND o.uid > 0 AND o.email_id = ''
		ORDER BY o.folder, o.uid LIMIT ?`, jsonOf(ids), maxWithoutEmailID)
	if err != nil {
		return nil, wrap("unpaired copies", err)
	}
	defer rows.Close()
	var out []UnpairedFolder
	for rows.Next() {
		var folder, uid int64
		if err := rows.Scan(&folder, &uid); err != nil {
			return nil, wrap("unpaired copies", err)
		}
		if uid <= 0 || uid > int64(^uint32(0)) {
			continue
		}
		if n := len(out); n == 0 || out[n-1].Folder != model.FolderID(folder) {
			out = append(out, UnpairedFolder{Folder: model.FolderID(folder)})
		}
		last := &out[len(out)-1]
		last.UIDs = append(last.UIDs, uint32(uid))
	}
	return out, wrap("unpaired copies", rows.Err())
}

// SetEmailIDs keeps the ids across folders of the folder's messages, by uid, while the folder is
// still numbered uidValidity: a folder renumbered meanwhile (by a sync, while a search read the
// ids outside the account's turn) is left as it is.
func (s *Store) SetEmailIDs(ctx context.Context, folder model.FolderID, uidValidity uint32, ids map[uint32]string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.write(ctx, "set email ids", func(tx execer) error {
		var held int64
		if err := tx.QueryRowContext(ctx, `SELECT uid_validity FROM folder WHERE id = ?`, int64(folder)).Scan(&held); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if held != int64(uidValidity) {
			return nil
		}
		for uid, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE message SET email_id = ? WHERE `+byFolderUID,
				id, int64(folder), int64(uid)); err != nil {
				return err
			}
		}
		return nil
	})
}
