// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Bodies out of the rows: a message's raw body, its header block and its body kept encrypted live
// in message_body, keyed by the message's id, so a message row is a few hundred bytes and a read
// of many rows never walks a body's overflow pages.
//
// The message row keeps what reads of many rows need: its body column is the mark of a body held
// (an empty blob while message_body holds it, NULL for none), so has_body, fetching ahead and
// making room read the row and its partial indexes (message_without_body, message_with_body) as
// before, at every stage of the move and with no index built; body_bytes is the body's length
// (the space held), and sealed_state whether its body is kept encrypted (0 not known yet, 1 plain,
// 2 encrypted).
//
// A row is moved once message_body has a row for it: its header and sealed body are then NULL in
// the row, its body column the mark, and its body_bytes and sealed_state set. Every write of a
// body, a header or a sealed body moves its row first (moveRow) and writes into message_body; the
// rows held from before the migration are moved by the upkeep in groups (moveStep), the newest
// first. Until a row is moved, a reader reads it from the row itself (bodyOf, bodyBytesOf,
// sealedBodyOf), so every read is right before, during and after the move.

// fillBodies is the body move's place in store_fill: at is the lowest id moved (the move goes
// down from the newest), until the newest id when the migration ran.
const fillBodies = "bodies"

// opMoveBodies is the write gate's name of a group of the body move.
const opMoveBodies = "move bodies"

// bodiesMigration is the schema of the bodies' table and the row's columns that stand for a body,
// and the progress of the move and of the compaction after it (compact.go): no data is moved (the
// upkeep moves it). It is a migration: once released it never changes.
func bodiesMigration() string {
	return `ALTER TABLE message ADD COLUMN body_bytes INTEGER;
	ALTER TABLE message ADD COLUMN sealed_state INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE message_body (
		id          INTEGER PRIMARY KEY REFERENCES message(id) ON DELETE CASCADE,
		header      BLOB,
		sealed_body BLOB,
		body        BLOB
	);
	INSERT INTO store_fill (step, at, until, cleared, done)
		SELECT 'bodies', COALESCE(MAX(id), 0) + 1, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message;
	INSERT INTO store_fill (step, at, until, cleared, done)
		SELECT 'compact', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message`
}

// bodyBytesOf is, in SQL, the bytes of message m's body held: kept with it, or its row's body
// while the row has not moved.
func bodyBytesOf(m string) string {
	return `COALESCE(` + m + `.body_bytes, length(` + m + `.body))`
}

// sealedBodyOf is, in SQL, whether message m holds its body encrypted: as kept with it, or its
// row's sealed body while the row has not moved.
func sealedBodyOf(m string) string {
	return `(CASE ` + m + `.sealed_state WHEN 0 THEN ` + m + `.sealed_body IS NOT NULL ELSE ` + m + `.sealed_state = 2 END)`
}

// bodyParts is what a message holds besides its row: its raw body (nil for none), its header
// block and its body kept encrypted.
type bodyParts struct {
	body, header, sealed []byte
}

// bodyOf is the message's body, header block and sealed body: from message_body, else from its
// row while it has not moved. ErrNoSuchMessage when there is no such message.
func bodyOf(ctx context.Context, q execer, id int64) (bodyParts, error) {
	var p bodyParts
	err := q.QueryRowContext(ctx, `SELECT COALESCE(b.body, m.body), COALESCE(b.header, m.header),
		COALESCE(b.sealed_body, m.sealed_body) FROM message m LEFT JOIN message_body b ON b.id = m.id WHERE m.id = ?`, id).
		Scan(&p.body, &p.header, &p.sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return bodyParts{}, ErrNoSuchMessage
	}
	return p, err
}

// heldHeader is the message's header block, as bodyOf reads it, without reading its body.
func heldHeader(ctx context.Context, q execer, id int64) ([]byte, error) {
	var header []byte
	err := q.QueryRowContext(ctx, `SELECT COALESCE(b.header, m.header) FROM message m
		LEFT JOIN message_body b ON b.id = m.id WHERE m.id = ?`, id).Scan(&header)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchMessage
	}
	return header, err
}

// copyRow copies what row id holds of its body into message_body, when it has not moved yet:
// moved is whether it copied, bytes what. The row is left as it is: the caller clears it (moved).
func copyRow(ctx context.Context, tx execer, id int64) (moved bool, bytes int64, err error) {
	err = tx.QueryRowContext(ctx, `INSERT OR IGNORE INTO message_body (id, header, sealed_body, body)
		SELECT id, header, sealed_body, body FROM message WHERE id = ?
		RETURNING COALESCE(length(header), 0) + COALESCE(length(sealed_body), 0) + COALESCE(length(body), 0)`, id).Scan(&bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	return err == nil, bytes, err
}

// movedRow is, in an UPDATE of a message row, the row cleared of what copyRow copied: its header
// and sealed body gone, its body's length and whether it is kept encrypted set. Its body column,
// the mark, is the caller's.
const movedRow = `header = NULL, sealed_body = NULL, body_bytes = COALESCE(body_bytes, length(body), 0),
	sealed_state = CASE WHEN sealed_state != 0 THEN sealed_state WHEN sealed_body IS NULL THEN 1 ELSE 2 END`

// moveRow moves what row id holds of its body into message_body, when it is still in the row,
// and answers the bytes moved; a row moved already, or none, is left as it is.
func moveRow(ctx context.Context, tx execer, id int64) (int64, error) {
	moved, bytes, err := copyRow(ctx, tx, id)
	if err != nil || !moved {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE message SET body = CASE WHEN body IS NULL THEN NULL ELSE X'' END, `+movedRow+`
		WHERE id = ?`, id)
	return bytes, err
}

// blob is b as a statement's argument: NULL for nil.
func blob(b []byte) any {
	if b == nil {
		return nil
	}
	return b
}

// putBody keeps raw as the message's body (nil for none), with its mark and length in the row, in
// one write of the row; ErrNoSuchMessage when there is no such message.
func putBody(ctx context.Context, tx execer, id int64, raw []byte) error {
	if _, _, err := copyRow(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message_body SET body = ? WHERE id = ?`, blob(raw), id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE message SET body = CASE WHEN ?1 THEN X'' END, `+movedRow+`, body_bytes = ?2
		WHERE id = ?3`, raw != nil, len(raw), id)
	return changed(res, err, ErrNoSuchMessage)
}

// putHeader keeps header as the message's header block; the row is written only when it moves.
func putHeader(ctx context.Context, tx execer, id int64, header []byte) error {
	if _, err := moveRow(ctx, tx, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE message_body SET header = ? WHERE id = ?`, blob(header), id)
	return err
}

// putSealedBody keeps sealed as the message's body kept encrypted (nil for none), and the row's
// sealed_state with it, in one write of the row.
func putSealedBody(ctx context.Context, tx execer, id int64, sealed []byte) error {
	if _, _, err := copyRow(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message_body SET sealed_body = ? WHERE id = ?`, blob(sealed), id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET body = CASE WHEN body IS NULL THEN NULL ELSE X'' END, `+movedRow+`,
		sealed_state = CASE WHEN ? THEN 2 ELSE 1 END WHERE id = ?`, sealed != nil, id)
	return err
}

// warmMove reads what the next group of the move will move, outside the write gate, so the group
// finds its pages read already and holds the store only to write: the group reads them again in
// its transaction, so a row changed or gone meanwhile is moved as it is then.
func (s *Store) warmMove(ctx context.Context) error {
	r, err := fillRangeOf(ctx, s.readDB(ctx), fillBodies)
	if err != nil || r.done {
		return err
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT body, header, sealed_body FROM message WHERE id < ? ORDER BY id DESC LIMIT ?`,
		r.at, moveBatch)
	if err != nil {
		return err
	}
	defer rows.Close()
	var bytes int
	for rows.Next() && bytes <= s.moveBytes {
		var body, header, sealed sql.RawBytes
		if err := rows.Scan(&body, &header, &sealed); err != nil {
			return err
		}
		bytes += len(body) + len(header) + len(sealed)
	}
	return rows.Err()
}

// moveBatch is how many ids a group of the move reads at a time.
const moveBatch = 64

// moveBytes is the most a group of the move carries besides its first row (Store.moveBytes): a group's time is
// mostly its commit writing what it moved to the log, so its bytes bound it as well as its clock.
const moveBytes = 256 << 10

// moveStep is one group of the body move, a transaction of the upkeep's class: the rows below
// where it stopped, the newest first, each moved (moveRow), until the group has run the store's
// moveSlice or the next row would take it past its moveBytes (one row at least, so a large body ends
// its group alone). Its progress is kept in the group's transaction; done is whether every row
// held before the migration is moved.
func (s *Store) moveStep(ctx context.Context) (bool, error) {
	var (
		done  bool
		bytes int64
	)
	if err := s.readAhead(ctx, s.warmMove); err != nil {
		return false, err
	}
	err := s.writeClassRows(ctx, classUpkeep, opMoveBodies, 0, func(tx execer) error {
		bytes = 0
		r, err := fillRangeOf(ctx, tx, fillBodies)
		if err != nil || r.done {
			done = r.done
			return err
		}
		started := time.Now()
		next, moved := r.at, 0
		for {
			rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(length(body), 0) + COALESCE(length(header), 0)
				+ COALESCE(length(sealed_body), 0) FROM message WHERE id < ? ORDER BY id DESC LIMIT ?`, next, moveBatch)
			if err != nil {
				return err
			}
			type sized struct{ id, bytes int64 }
			var batch []sized
			for rows.Next() {
				var b sized
				if err := rows.Scan(&b.id, &b.bytes); err != nil {
					_ = rows.Close()
					return err
				}
				batch = append(batch, b)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if len(batch) == 0 {
				done = true
				_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = 0, done = 1 WHERE step = ?`, fillBodies)
				return err
			}
			for _, b := range batch {
				if moved > 0 && (time.Since(started) >= s.moveSlice || bytes+b.bytes > int64(s.moveBytes)) {
					_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, next, fillBodies)
					return err
				}
				n, err := moveRow(ctx, tx, b.id)
				if err != nil {
					return err
				}
				bytes, next, moved = bytes+n, b.id, moved+1
			}
		}
	})
	if err != nil {
		return false, err
	}
	s.lastGroupBytes.Store(bytes)
	return done, nil
}
