// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/outwright/outwright-engine/model"
)

// A numbering of the uids this store gives a folder's messages (Graph's and JMAP's have none of
// their own): the table keeping each folder's next uid.
type numbering struct{ next, set string }

var (
	graphNumbering = numbering{next: `SELECT next_uid FROM graph_folder WHERE folder = ?`,
		set: `UPDATE graph_folder SET next_uid = ? WHERE folder = ?`}
	jmapNumbering = numbering{next: `SELECT next_uid FROM jmap_folder WHERE folder = ?`,
		set: `UPDATE jmap_folder SET next_uid = ? WHERE folder = ?`}
)

// highestUID is the highest uid the folder (?1) holds, 0 for none, read from its uid index
// (message_folder_uid, partial on uid > 0).
const highestUID = `SELECT COALESCE(MAX(uid), 0) FROM message WHERE folder = ?1 AND uid > 0`

// nextUIDs gives the first of n uids in a row (all n of them, or ErrUIDsSpent) of the folder's numbering: from 1 upward, past every
// uid the folder holds, and never the same twice. ErrNoSuchFolder for a folder the numbering has
// no row for.
func (s *Store) nextUIDs(ctx context.Context, op string, by numbering, folder model.FolderID, n int) (uint32, error) {
	n = max(n, 1)
	if uint64(n) > math.MaxUint32 {
		return 0, ErrUIDsSpent
	}
	var uid int64
	err := s.write(ctx, op, func(tx execer) error {
		var next, held int64
		err := tx.QueryRowContext(ctx, by.next, int64(folder)).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchFolder
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, highestUID, int64(folder)).Scan(&held); err != nil {
			return err
		}
		uid = max(next, held+1, 1)
		if uid+int64(n)-1 > math.MaxUint32 {
			return ErrUIDsSpent
		}
		_, err = tx.ExecContext(ctx, by.set, uid+int64(n), int64(folder))
		return err
	})
	if err != nil {
		return 0, err
	}
	return uint32(uid), nil
}

// heldByKey runs query (?1 a folder, ?2 a JSON array of keys) answering (key, message) rows, as a
// map; no keys, no read.
func heldByKey(ctx context.Context, db *sql.DB, op, query string, folder int64, keys []string) (map[string]model.MessageID, error) {
	out := make(map[string]model.MessageID, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, query, folder, jsonOf(keys))
	if err != nil {
		return nil, wrap(op, err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var id int64
		if err := rows.Scan(&key, &id); err != nil {
			return nil, wrap(op, err)
		}
		out[key] = model.MessageID(id)
	}
	return out, wrap(op, rows.Err())
}
