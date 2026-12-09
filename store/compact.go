// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"strings"
	"time"
)

// The message table made dense: once the bodies have left the rows (bodies.go), each row held from
// before is a few hundred bytes on a page laid out for its body's first kilobytes, and SQLite
// never packs pages a row grew smaller on (it rebalances a page only on a delete). Measured on the
// owner's store, the rows took 27,557 pages after the move, 8,760 packed: a read of many rows
// (a recipient's search checking mail by mail) read three times the pages.
//
// The compaction deletes the rows held from before and writes them back with their ids, a group
// at a time, oldest first: the deletes have SQLite merge the pages they empty, so the rows land
// packed. Each group is one transaction of the upkeep's class on a connection whose foreign keys
// are off (nothing cascades: every child row keeps its message), with the table's triggers
// dropped and made again in it (nothing kept on write sees a row go and come back the same), so no
// reader ever sees a row missing or a trigger gone, and a stop anywhere leaves the store whole.
// Each group changes the schema, so a connection's next statement reads it again: measured, a read
// after a group takes 0.02 ms more than one before it, once per connection, and the upkeep runs
// only while the owner is idle.
// The indexes are kept by the deletes and inserts themselves; no table is made beside it, so the
// schema, its index names and sqlite_sequence stay as they are.

// fillCompact is the compaction's place in store_fill: at is the last id written back, until the
// newest id when the migration ran (a row added since is written small, at the end).
const fillCompact = "compact"

// opCompact is the write gate's name of a group of the compaction.
const opCompact = "compact messages"

// compactBatch is how many rows the compaction reads, deletes and writes back at a time.
const compactBatch = 16

// compactSlice is how long a group of the compaction rewrites rows: a quarter of maxHold, as the
// triggers made again and the commit, which writes every page and index the rows touched, take
// about as long again.
const compactSlice = maxHold / 8

// compactStep is one group of the compaction, a transaction of the upkeep's class: the rows after
// where it stopped, compactBatch at a time, deleted and written back as they were until the group
// has run compactSlice, or the store's moveSlice when a test lowers it (one batch at least). done
// is whether every row held from before the migration is.
func (s *Store) compactStep(ctx context.Context) (bool, error) {
	var done bool
	if err := s.readAhead(ctx, s.warmCompact); err != nil {
		return false, err
	}
	err := s.writeClassUnkeyed(ctx, classUpkeep, opCompact, func(tx execer) error {
		r, err := fillRangeOf(ctx, tx, fillCompact)
		if err != nil || r.done {
			done = r.done
			return err
		}
		triggers, err := tableTriggers(ctx, tx, "message")
		if err != nil {
			return err
		}
		for _, t := range triggers {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER `+quoteName(t.name)); err != nil {
				return err
			}
		}
		started := time.Now()
		at := r.at
		for {
			last, n, err := rewriteRows(ctx, tx, at, r.until)
			if err != nil {
				return err
			}
			if n > 0 {
				at = last
			}
			if n < compactBatch {
				done = true
				at = r.until
				break
			}
			if time.Since(started) >= min(s.moveSlice, compactSlice) {
				break
			}
		}
		for _, t := range triggers {
			if _, err := tx.ExecContext(ctx, t.sql); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ?, done = ? WHERE step = ?`, at, done, fillCompact)
		return err
	})
	if err != nil {
		return false, err
	}
	return done, nil
}

// compactWarm is how many rows ahead the compaction reads before a group: more than a group takes.
const compactWarm = 4 * compactBatch

// warmCompact reads, outside the write gate, the rows the next group of the compaction will write
// back and their entries in each of the table's indexes, so the group finds those pages read and
// holds the store only to write them; the group reads the rows again in its transaction, so a row
// changed or gone meanwhile is written back as it is then.
func (s *Store) warmCompact(ctx context.Context) error {
	r, err := fillRangeOf(ctx, s.db, fillCompact)
	if err != nil || r.done {
		return err
	}
	var last int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), ?) FROM (SELECT id FROM message WHERE id > ? AND id <= ?
		ORDER BY id LIMIT ?)`, r.at, r.at, r.until, compactWarm).Scan(&last); err != nil || last == r.at {
		return err
	}
	shapes, err := indexShapes(ctx, s.db)
	if err != nil {
		return err
	}
	for _, shape := range shapes {
		if shape.table != "message" {
			continue
		}
		cols := strings.Join(shape.cols, ", ")
		where := ""
		if shape.where != "" {
			where = "(" + shape.where + ") AND "
		}
		var n int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message INDEXED BY `+shape.quotedIndexed+` WHERE `+where+
			`(`+cols+`) IN (SELECT `+cols+` FROM message WHERE id > ? AND id <= ?)`, r.at, last).Scan(&n); err != nil {
			return err
		}
	}
	return nil
}

// trigger is a trigger as the schema keeps it: its name and the statement that makes it.
type trigger struct{ name, sql string }

// tableTriggers are the triggers on table, in the order they were made.
func tableTriggers(ctx context.Context, tx execer, table string) ([]trigger, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ?
		ORDER BY rowid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []trigger
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.name, &t.sql); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// quoteName is name quoted as an SQL identifier.
func quoteName(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// rewriteRows deletes the next compactBatch message rows after at, up to until, and writes them
// back as they were: the last id and how many.
func rewriteRows(ctx context.Context, tx execer, at, until int64) (last int64, n int, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT * FROM message WHERE id > ? AND id <= ? ORDER BY id LIMIT ?`,
		at, until, compactBatch)
	if err != nil {
		return 0, 0, err
	}
	columns, err := rows.Columns()
	if err != nil {
		_ = rows.Close()
		return 0, 0, err
	}
	var values []any
	for rows.Next() {
		row := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		for i, v := range row {
			// A blob of no bytes reads as a nil slice, which would be written back as NULL.
			if b, ok := v.([]byte); ok && b == nil {
				row[i] = []byte{}
			}
		}
		if id, ok := row[0].(int64); ok {
			last = id
		}
		values = append(values, row...)
		n++
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}
	if n == 0 {
		return 0, 0, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id > ? AND id <= ?`, at, last); err != nil {
		return 0, 0, err
	}
	row := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(columns)), ", ") + ")"
	_, err = tx.ExecContext(ctx, `INSERT INTO message VALUES `+strings.TrimSuffix(strings.Repeat(row+", ", n), ", "),
		values...)
	return last, n, err
}
