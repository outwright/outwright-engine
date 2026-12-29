// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// fillNames is the attachment names' place in store_fill: at is the last message whose kept names
// were decoded, until the newest message when the migration ran (namesMigration).
const fillNames = "names"

// opNames is the write gate's name of a group of the names' decoding.
const opNames = "decode names"

// namesMigration marks the attachment names a sync kept before it decoded them (RFC 2047 words
// left as the server gave them) for the upkeep to decode once (namesStep). It is a migration:
// once released it never changes.
const namesMigration = `INSERT INTO store_fill (step, at, until, cleared, done)
	SELECT 'names', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message`

// namesStep is one group of the names' decoding: the kept names of the next group of messages of
// IMAP accounts that hold encoded words are decoded by decode (the composition's mime.FileName), in the upkeep's
// class. Without a decoder it does nothing and leaves the step for a run that has one.
func (s *Store) namesStep(decode func(string) string, fromBody func([]byte) map[string]string) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if decode == nil {
			return true, nil
		}
		return s.stepGroup(ctx, opNames, func(tx execer, n int) (bool, error) {
			r, err := fillRangeOf(ctx, tx, fillNames)
			if err != nil || r.done {
				return r.done, err
			}
			last, got, err := nextIDs(ctx, tx, r, n)
			if err != nil {
				return false, err
			}
			if got == 0 {
				_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = until, done = 1 WHERE step = ?`, fillNames)
				return true, err
			}
			// Only an IMAP account's: a JMAP or Graph server gave its names decoded.
			rows, err := tx.QueryContext(ctx, `SELECT x.message, x.section, x.name FROM message_attachment x
				JOIN message m ON m.id = x.message JOIN account a ON a.id = m.account
				WHERE x.message > ? AND x.message <= ? AND x.name LIKE '%=?%?=%'
				AND COALESCE(json_extract(a.data, '$.mailVia'), '') IN ('imap', '')`, r.at, last)
			if err != nil {
				return false, err
			}
			type named struct {
				message       int64
				section, name string
			}
			var found []named
			for rows.Next() {
				var x named
				if err := rows.Scan(&x.message, &x.section, &x.name); err != nil {
					_ = rows.Close()
					return false, err
				}
				found = append(found, x)
			}
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return false, err
			}
			for _, x := range found {
				if decoded := decode(x.name); decoded != x.name {
					if _, err := tx.ExecContext(ctx, `UPDATE message_attachment SET name = ? WHERE message = ? AND section = ?`,
						decoded, x.message, x.section); err != nil {
						return false, err
					}
				}
			}
			upTo := last
			if fromBody != nil {
				if upTo, err = nameFromBodies(ctx, tx, s.moveBytes, r.at, last, fromBody); err != nil {
					return false, err
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, upTo, fillNames)
			return false, err
		})
	}
}

// nameFromBodies names, from their bodies held (never a protected one: what is held of it is what
// opening it found, which its structure's sections do not name), the files of the messages after at up
// to last that were kept without a name (a structure's RFC 2231 name an earlier sync did not
// read), as an opened message names them (NameAttachments); an IMAP account's only. The bodies a
// group reads are bounded as the move's are (moveBytes, one at least), since they are read under
// the write gate: upTo is the last message done, last when every one was.
func nameFromBodies(ctx context.Context, tx execer, limit int, at, last int64, fromBody func([]byte) map[string]string) (upTo int64, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT x.message FROM message_attachment x
		JOIN message m ON m.id = x.message JOIN account a ON a.id = m.account
		WHERE x.message > ? AND x.message <= ? AND x.name = '' AND m.is_protected = 0
		AND COALESCE(json_extract(a.data, '$.mailVia'), '') IN ('imap', '') ORDER BY x.message`, at, last)
	if err != nil {
		return at, err
	}
	var unnamed []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return at, err
		}
		unnamed = append(unnamed, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return at, err
	}
	read, upTo := 0, at
	for _, id := range unnamed {
		held, err := bodyOf(ctx, tx, id)
		if err != nil || held.body == nil {
			// A body not held, or kept sealed: named when it is opened.
			upTo = id
			continue
		}
		if read > 0 && read+len(held.body) > limit {
			// The rest in the next group.
			return upTo, nil
		}
		read += len(held.body)
		for section, name := range fromBody(held.body) {
			if strings.TrimSpace(name) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message_attachment SET name = ? WHERE message = ? AND section = ? AND name = ''`,
				name, id, section); err != nil {
				return at, err
			}
		}
		upTo = id
	}
	return last, nil
}

// NameAttachments gives the message's kept attachments that have no name the names by section
// (the body's reading, which a server's structure lacked); a name kept stays.
func (s *Store) NameAttachments(ctx context.Context, message model.MessageID, names map[string]string) error {
	return s.write(ctx, "name attachments", func(tx execer) error {
		for section, name := range names {
			if strings.TrimSpace(name) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message_attachment SET name = ? WHERE message = ? AND section = ? AND name = ''`,
				name, int64(message), section); err != nil {
				return err
			}
		}
		return nil
	})
}
