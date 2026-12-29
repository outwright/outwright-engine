// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"math"

	"github.com/outwright/outwright-engine/model"
)

// RestKind is what an owed rest does: marks read (mark all read) or sorts a sender's mail.
type RestKind string

// The kinds of rests owed.
const (
	RestRead RestKind = "read"
	RestSort RestKind = "sort"
)

// Rest is the rest of an owner's change to many messages, written after the change answered and
// owed until it is done: kept in the store as it begins, so a pause or the engine's end leaves it
// to finish later, never undone. A read marks read the unread mail of Folder (0: every account's
// Inbox) held when it answered (an id up to Held); a sort sorts Sender's mail into Class.
type Rest struct {
	ID     int64
	Kind   RestKind
	Folder model.FolderID
	Held   model.MessageID
	Sender string
	Class  model.InboxClass
}

// bulkPage is how many rows one read of a rest gives; the rest reads the next page below it.
var bulkPage = maxRows * 10

// BulkPageRows is how many rows one read of a rest gives.
func (s *Store) BulkPageRows() int {
	if s.pool.BulkPage > 0 {
		return s.pool.BulkPage
	}
	return bulkPage
}

// OweRest keeps a rest as owed, and answers its id.
func (s *Store) OweRest(ctx context.Context, r Rest) (int64, error) {
	var id int64
	err := s.write(ctx, "owe rest", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO owed_rest (kind, folder, held, sender, class) VALUES (?, ?, ?, ?, ?)`,
			string(r.Kind), int64(r.Folder), int64(r.Held), r.Sender, string(r.Class))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// OwedRests is every rest owed, the oldest first (at most maxRows).
func (s *Store) OwedRests(ctx context.Context) ([]Rest, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, kind, folder, held, sender, class FROM owed_rest ORDER BY id LIMIT ?`, maxRows)
	if err != nil {
		return nil, wrap("owed rests", err)
	}
	defer rows.Close()
	var out []Rest
	for rows.Next() {
		var r Rest
		var kind, class string
		var folder, held int64
		if err := rows.Scan(&r.ID, &kind, &folder, &held, &r.Sender, &class); err != nil {
			return nil, wrap("owed rests", err)
		}
		r.Kind, r.Folder, r.Held, r.Class = RestKind(kind), model.FolderID(folder), model.MessageID(held), model.InboxClass(class)
		out = append(out, r)
	}
	return out, wrap("owed rests", rows.Err())
}

// RestPaid forgets a rest owed: it is done.
func (s *Store) RestPaid(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM owed_rest WHERE id = ?`, id)
	return wrap("rest paid", err)
}

// UnreadHeld is the unread messages of a folder, or (folder 0) of every account's Inbox, below the
// id below, the newest first, at most limit (and at most bulkPage): the next page of a mark all
// read's rest, whose next page is below the last id of this one.
func (s *Store) UnreadHeld(ctx context.Context, folder model.FolderID, below model.MessageID, limit int) ([]model.MessageID, error) {
	most := clampLimit(limit, s.BulkPageRows())
	if most == 0 || below <= 0 {
		return nil, nil
	}
	q, args := `SELECT id FROM message WHERE id < ? AND is_read = 0 AND folder IN (SELECT id FROM folder WHERE kind = 'inbox' AND account NOT IN `+hiddenAccounts+`)
		ORDER BY id DESC LIMIT ?`, []any{int64(min(below, math.MaxInt64))}
	if folder != 0 {
		q, args = `SELECT id FROM message WHERE id < ? AND is_read = 0 AND folder = ? ORDER BY id DESC LIMIT ?`,
			[]any{int64(below), int64(folder)}
	}
	ids, err := messageIDs(ctx, s.readDB(ctx), q, append(args, most)...)
	return ids, wrap("unread held", err)
}

// inPages is a bulk write over the rows query (a SELECT of ids, with args) selects, page after page
// of bulkPage ids read by id (the lowest first), each page written in groups (inGroups) by step,
// until a read gives none: however many rows, none is left for one long write after it. A row step
// leaves is passed over, never read again.
func (s *Store) inPages(ctx context.Context, op, query string, args []any, step func(tx execer, ids []int64) error) error {
	return s.eachPage(ctx, op, query, args, func(ids []int64) error {
		return s.inGroups(ctx, op, len(ids), func(tx execer, from, to int) error { return step(tx, ids[from:to]) })
	})
}

// allIDs is every id query (a SELECT of ids, with args) selects, read page after page of bulkPage
// ids, the lowest first.
func (s *Store) allIDs(ctx context.Context, op, query string, args ...any) ([]model.MessageID, error) {
	var out []model.MessageID
	err := s.eachPage(ctx, op, query, args, func(ids []int64) error {
		for _, id := range ids {
			out = append(out, model.MessageID(id))
		}
		return nil
	})
	return out, err
}

// eachPage hands each page of bulkPage ids query selects to do, read by id, the lowest first,
// until a read gives none.
func (s *Store) eachPage(ctx context.Context, op, query string, args []any, do func(ids []int64) error) error {
	after := int64(math.MinInt64)
	for {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id FROM (`+query+`) WHERE id > ? ORDER BY id LIMIT ?`,
			append(append([]any(nil), args...), after, s.BulkPageRows())...)
		if err != nil {
			return wrap(op, err)
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return wrap(op, err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return wrap(op, err)
		}
		if len(ids) == 0 {
			return nil
		}
		if err := do(ids); err != nil {
			return err
		}
		if len(ids) < s.BulkPageRows() {
			return nil
		}
		after = ids[len(ids)-1]
	}
}
