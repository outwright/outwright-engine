// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// SealHeld stores encrypted up to batch rows still holding decrypted values plain (written before
// the store had a sealer), in one write, and answers how many; 0 once none is left or the store
// has no sealer.
func (s *Store) SealHeld(ctx context.Context, batch int) (int, error) {
	if s.seal == nil {
		return 0, nil
	}
	done := 0
	err := s.write(ctx, "seal held", func(tx execer) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, `+sqlEncrypts+` FROM message
			WHERE (`+sqlEncrypts+` AND (sealed_subject IS NULL OR (NOT `+sealedBodyOf("message")+` AND `+bodyBytesOf("message")+` > 0)))
			OR (NOT `+sqlEncrypts+` AND is_protected = 1 AND is_decrypted = 1 AND sealed_subject IS NULL)
			ORDER BY id LIMIT ?`, clampLimit(batch, maxRows))
		if err != nil {
			return err
		}
		type held struct {
			id   int64
			kind sealKind
		}
		var todo []held
		for rows.Next() {
			var (
				id    int64
				draft bool
			)
			if err := rows.Scan(&id, &draft); err != nil {
				_ = rows.Close()
				return err
			}
			kind := sealReceived
			if draft {
				kind = sealDraft
			}
			todo = append(todo, held{id, kind})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, h := range todo {
			if err := sealPlainRow(ctx, tx, h.id, h.kind); err != nil {
				return err
			}
		}
		done = len(todo)
		return nil
	})
	return done, wrap("seal held", err)
}

// sqlEncrypts is encrypts in SQL: a kept requirement that asks for encryption, one that does not
// read, or one of a kind not known (never read as plain); only signing alone and a plain choice
// are plain.
const sqlEncrypts = `(protection IS NOT NULL AND (json_valid(protection) = 0 OR
	(COALESCE(json_extract(protection, '$.kind'), '') != 'sign' AND COALESCE(json_extract(protection, '$.plainChosen'), 0) = 0)))`

// Unopenable is a row whose encrypted values cannot be opened with this device's key.
type Unopenable struct {
	ID      model.MessageID
	Account model.AccountID
	// Draft: a draft to be encrypted, whose body went with its key.
	Draft bool
}

// keyLoading is a sealer that knows whether its key loaded: a locked secret store is no key lost.
type keyLoading interface{ KeyLoaded() bool }

// Unopenable is up to batch rows after after (by id) whose encrypted values cannot be opened, and
// the id to go on after (0 once all are read). It names none unless the sealer's key loaded, so
// a secret store that is only locked never has anything dropped; the key is asked for only once a
// value kept encrypted is found, so a store holding none never touches the secret store.
func (s *Store) Unopenable(ctx context.Context, after model.MessageID, batch int) ([]Unopenable, model.MessageID, error) {
	k, ok := s.seal.(keyLoading)
	if s.seal == nil || !ok {
		return nil, 0, nil
	}
	n := clampLimit(batch, maxRows)
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, m.account, m.sealed_subject, m.sealed_preview,
		CASE WHEN `+sealedBodyOf("m")+` THEN COALESCE(b.sealed_body, m.sealed_body) END,
		EXISTS (SELECT 1 FROM pending_action p WHERE json_extract(p.action, '$.message') = m.id)
		FROM message m LEFT JOIN message_body b ON b.id = m.id
		WHERE m.id > ? AND (m.sealed_subject IS NOT NULL OR m.sealed_preview IS NOT NULL OR `+sealedBodyOf("m")+`)
		ORDER BY m.id LIMIT ?`, int64(after), n)
	// A draft whose send or save is queued is never let go of: the send tells the owner instead.
	if err != nil {
		return nil, 0, wrap("unopenable", err)
	}
	defer rows.Close()
	var (
		out  []Unopenable
		last int64
		read int
	)
	for rows.Next() {
		var (
			id                     int64
			account                string
			subject, preview, body []byte
			queued                 bool
		)
		if err := rows.Scan(&id, &account, &subject, &preview, &body, &queued); err != nil {
			return nil, 0, wrap("unopenable", err)
		}
		last, read = id, read+1
		if read == 1 && !k.KeyLoaded() {
			return nil, 0, nil
		}
		if queued {
			continue
		}
		for _, v := range [][]byte{subject, preview, body} {
			if v == nil {
				continue
			}
			if _, ok := s.seal.Open(id, v); !ok {
				out = append(out, Unopenable{ID: model.MessageID(id), Account: model.AccountID(account), Draft: body != nil})
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, wrap("unopenable", err)
	}
	if read < n {
		last = 0
	}
	return out, model.MessageID(last), nil
}

// DropSealed lets go of a row's encrypted values that cannot be opened: a received message goes
// back to unopened (opening it again stores it anew), a draft loses its body, fetched again from
// the server.
func (s *Store) DropSealed(ctx context.Context, id model.MessageID, draft bool) error {
	return s.write(ctx, "drop sealed", func(tx execer) error {
		if err := clearSealed(ctx, tx, int64(id)); err != nil {
			return err
		}
		q := `UPDATE message SET is_decrypted = 0, preview = '' WHERE id = ?`
		if draft {
			q = `UPDATE message SET preview = '' WHERE id = ?`
		}
		if _, err := tx.ExecContext(ctx, q, int64(id)); err != nil || !draft {
			return err
		}
		return putBody(ctx, tx, int64(id), nil)
	})
}

// ErrSealedLocked is a value kept encrypted while this device's key is not available (a locked
// secret store): it can be read later.
var ErrSealedLocked = errors.New("store: kept encrypted, and the key is not available now")

// ErrSealedLost is a value kept encrypted that this device's key cannot open.
var ErrSealedLost = errors.New("store: kept encrypted under a key this device does not have")

// Checkpoint moves the write-ahead log into the file and empties it, so no page written before
// (decrypted text stored encrypted since) is left in the log.
func (s *Store) Checkpoint(ctx context.Context) error {
	_, err := s.exec(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return wrap("checkpoint", err)
}

// Unindexed is up to batch rows after after (by id) kept encrypted with no fingerprints, while the
// sealer makes them (Plus became active since they were stored), and the id to go on after (0
// once all are read).
func (s *Store) Unindexed(ctx context.Context, after model.MessageID, batch int) ([]Unopenable, model.MessageID, error) {
	if s.seal == nil || !s.seal.Indexes() {
		return nil, 0, nil
	}
	n := clampLimit(batch, maxRows)
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, account, `+sealedBodyOf("m")+` FROM message m
		WHERE id > ? AND sealed_subject IS NOT NULL AND NOT EXISTS (SELECT 1 FROM sealed_word w WHERE w.message = m.id)
		ORDER BY id LIMIT ?`, int64(after), n)
	if err != nil {
		return nil, 0, wrap("unindexed", err)
	}
	defer rows.Close()
	var out []Unopenable
	for rows.Next() {
		var u Unopenable
		var id int64
		var account string
		if err := rows.Scan(&id, &account, &u.Draft); err != nil {
			return nil, 0, wrap("unindexed", err)
		}
		u.ID, u.Account = model.MessageID(id), model.AccountID(account)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, wrap("unindexed", err)
	}
	var last model.MessageID
	if len(out) == n {
		last = out[len(out)-1].ID
	}
	return out, last, nil
}
