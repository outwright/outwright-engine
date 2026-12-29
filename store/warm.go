// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Read ahead: a group of the upkeep reads what it will read in its transaction before it asks for
// the write gate, on a read connection, so the pages are in memory when it writes and it holds
// the store only to write. Its transaction reads them again, so what changed meanwhile is written
// as it is then; reading ahead decides nothing.

// readAhead waits until the owner is idle (awaitOwnerIdle), so what it reads is not left to go
// cold, and then reads with warm; what warm fails to read is no error (the group reads it again).
func (s *Store) readAhead(ctx context.Context, warm func(ctx context.Context) error) error {
	if err := s.awaitOwnerIdle(ctx); err != nil {
		return err
	}
	if err := warm(ctx); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// drain reads every row of a query and lets go of it.
func drain(ctx context.Context, q execer, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	vals := make([]any, len(cols))
	for i := range vals {
		vals[i] = new(sql.RawBytes)
	}
	for rows.Next() {
		if err := rows.Scan(vals...); err != nil {
			return err
		}
	}
	return rows.Err()
}

// warmFill reads what the next group of the conversations' fill recounts: the next of an Inbox's
// messages newest first, or the account's next threads, and every message of their threads.
func (s *Store) warmFill(ctx context.Context) error {
	n := max(1, s.sizer(classUpkeep, opFill).size())
	var (
		account string
		threads []string
	)
	var folder int64
	var date, id sql.NullInt64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT ff.folder, f.account, ff.date, ff.id FROM conversation_filled ff
		JOIN folder f ON f.id = ff.folder JOIN conversation_fill cf ON cf.account = f.account
		WHERE ff.done = 0 AND cf.done = 0 ORDER BY ff.folder LIMIT 1`).Scan(&folder, &account, &date, &id)
	switch {
	case err == nil:
		q, args := `SELECT DISTINCT thread FROM (SELECT thread FROM message WHERE folder = ? ORDER BY date DESC, id DESC LIMIT ?)`,
			[]any{folder, n}
		if date.Valid {
			q, args = `SELECT DISTINCT thread FROM (SELECT thread FROM message WHERE folder = ? AND (date, id) < (?, ?)
				ORDER BY date DESC, id DESC LIMIT ?)`, []any{folder, date.Int64, id.Int64, n}
		}
		if threads, err = textColumn(ctx, s.readDB(ctx), q, args...); err != nil {
			return err
		}
	case errors.Is(err, sql.ErrNoRows):
		var at sql.NullString
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT account, thread FROM conversation_fill WHERE done = 0 AND cleared = 1
			ORDER BY account LIMIT 1`).Scan(&account, &at)
		if err != nil {
			return ignoreNoRows(err)
		}
		if threads, err = textColumn(ctx, s.readDB(ctx), `SELECT DISTINCT thread FROM message WHERE account = ? AND thread > ?
			ORDER BY thread LIMIT ?`, account, at.String, n); err != nil {
			return err
		}
	default:
		return err
	}
	if len(threads) == 0 {
		return nil
	}
	list, err := json.Marshal(threads)
	if err != nil {
		return err
	}
	return drain(ctx, s.readDB(ctx), `SELECT id, folder, thread, date, inbox_class, is_read, is_flagged, has_attachment
		FROM message WHERE account = ? AND thread IN (SELECT value FROM json_each(?))`, account, string(list))
}

// nextRange is the next group of a fill by id: past at, up to until, n rows; false when none.
func (s *Store) nextRange(ctx context.Context, step, op string) (fillRange, int64, bool, error) {
	r, err := fillRangeOf(ctx, s.readDB(ctx), step)
	if err != nil || r.done || !r.cleared {
		return r, 0, false, ignoreNoRows(err)
	}
	last, got, err := nextIDs(ctx, s.readDB(ctx), r, max(1, s.sizer(classUpkeep, op).size()))
	return r, last, err == nil && got > 0, err
}

// warmCopies reads what the next group of the copies' fill reads: its messages and each one's
// copies elsewhere.
func (s *Store) warmCopies(ctx context.Context) error {
	r, last, ok, err := s.nextRange(ctx, fillCopies, opCopies)
	if err != nil || !ok {
		return err
	}
	return drain(ctx, s.readDB(ctx), `SELECT m.id, NOT `+oneCopyCondition+` FROM message AS m
		WHERE m.id > ? AND m.id <= ? AND m.email_id != ''`, r.at, last)
}

// warmPeople reads what the next group of the people's fill reads and writes over: its messages'
// addresses, and the people and the address rows of each.
func (s *Store) warmPeople(ctx context.Context) error {
	r, last, ok, err := s.nextRange(ctx, fillPeople, opPeople)
	if err != nil || !ok {
		return err
	}
	return drain(ctx, s.readDB(ctx), `WITH x AS (SELECT id, date, folder, from_email, from_name, to_json, cc_json FROM message
		WHERE id > ?1 AND id <= ?2), b AS (`+batchPersons+`)
		SELECT b.a, p.sent, pm.role, n.name FROM b LEFT JOIN person p ON p.address = b.a
		LEFT JOIN person_message pm ON pm.address = b.a AND pm.date = b.date AND pm.message = b.id
		LEFT JOIN person_name n ON n.address = b.a AND n.name = b.n`, r.at, last)
}
