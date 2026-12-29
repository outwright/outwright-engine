// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Automatic replies (L73): each account's as last read from its server, kept whole as JSON (the
// engine reads and writes it as one), its path, and the owner's change not yet written.

// AutoReplies is the account's automatic replies as last read, the owner's queued change laid
// over them.
func (s *Store) AutoReplies(ctx context.Context, account string) (model.AutoReplies, error) {
	var out model.AutoReplies
	err := s.read(ctx, "auto replies", func(tx execer) error {
		var path, state, refused string
		err := tx.QueryRowContext(ctx, `SELECT path, state, refused FROM auto_replies WHERE account = ?`, account).
			Scan(&path, &state, &refused)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			if json.Unmarshal([]byte(state), &out) != nil {
				out = model.AutoReplies{}
			}
			out.Path, out.Refused = model.AutoReplyPath(path), refused
		}
		set, ok, err := autoReplyChange(ctx, tx, account)
		if err != nil {
			return err
		}
		if ok {
			out.AutoReplySetting, out.Pending = set, true
		}
		return nil
	})
	return out, err
}

// QueueAutoReplies keeps the owner's setting to write to the server.
func (s *Store) QueueAutoReplies(ctx context.Context, account string, set model.AutoReplySetting) error {
	data, err := json.Marshal(set)
	if err != nil {
		return wrap("queue auto replies", err)
	}
	return s.write(ctx, "queue auto replies", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO auto_reply_change (account, setting, queued_at) VALUES (?, ?, ?)
			ON CONFLICT (account) DO UPDATE SET setting = excluded.setting, queued_at = excluded.queued_at`,
			account, string(data), time.Now().Unix())
		return err
	})
}

// AutoReplyChange is the owner's setting not yet on the server; false for none.
func (s *Store) AutoReplyChange(ctx context.Context, account string) (model.AutoReplySetting, bool, error) {
	var set model.AutoReplySetting
	var ok bool
	err := s.read(ctx, "auto reply change", func(tx execer) error {
		var err error
		set, ok, err = autoReplyChange(ctx, tx, account)
		return err
	})
	return set, ok, err
}

func autoReplyChange(ctx context.Context, tx execer, account string) (model.AutoReplySetting, bool, error) {
	var data string
	err := tx.QueryRowContext(ctx, `SELECT setting FROM auto_reply_change WHERE account = ?`, account).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return model.AutoReplySetting{}, false, nil
	}
	if err != nil {
		return model.AutoReplySetting{}, false, err
	}
	var set model.AutoReplySetting
	if json.Unmarshal([]byte(data), &set) != nil {
		// A change that cannot be read is no change.
		return model.AutoReplySetting{}, false, nil
	}
	return set, true, nil
}

// SettleAutoReplies keeps what was read from the server (its path stays as SetAutoReplyPath
// kept it) and clears a refusal; the queued change goes only when it is still applied (the one
// just written), so a change made meanwhile stays.
func (s *Store) SettleAutoReplies(ctx context.Context, account string, read model.AutoReplies, applied *model.AutoReplySetting) error {
	read.Refused, read.Path = "", ""
	state, err := json.Marshal(read)
	if err != nil {
		return wrap("settle auto replies", err)
	}
	var done []byte
	if applied != nil {
		if done, err = json.Marshal(applied); err != nil {
			return wrap("settle auto replies", err)
		}
	}
	return s.write(ctx, "settle auto replies", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO auto_replies (account, state, refused) VALUES (?, ?, '')
			ON CONFLICT (account) DO UPDATE SET state = excluded.state, refused = ''`, account, string(state)); err != nil {
			return err
		}
		if done == nil {
			return nil
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM auto_reply_change WHERE account = ? AND setting = ?`, account, string(done))
		return err
	})
}

// DropAutoReplyChange drops the queued change the server refused (applied; nil drops whatever is
// queued), keeping why until the next read; a change queued meanwhile stays.
func (s *Store) DropAutoReplyChange(ctx context.Context, account, refused string, applied *model.AutoReplySetting) error {
	var done []byte
	if applied != nil {
		var err error
		if done, err = json.Marshal(applied); err != nil {
			return wrap("drop auto reply change", err)
		}
	}
	return s.write(ctx, "drop auto reply change", func(tx execer) error {
		query, args := `DELETE FROM auto_reply_change WHERE account = ?`, []any{account}
		if done != nil {
			query, args = query+` AND setting = ?`, append(args, string(done))
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO auto_replies (account, refused) VALUES (?, ?)
			ON CONFLICT (account) DO UPDATE SET refused = excluded.refused`, account, refused)
		return err
	})
}

// AutoReplyPath is the way the account's automatic replies reach its server.
func (s *Store) AutoReplyPath(ctx context.Context, account string) (model.AutoReplyPath, error) {
	var path string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT path FROM auto_replies WHERE account = ?`, account).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return model.AutoReplyPathUndecided, nil
	}
	if err != nil {
		return model.AutoReplyPathUndecided, wrap("auto reply path", err)
	}
	return model.AutoReplyPath(path), nil
}

// SetAutoReplyPath keeps the way the account's automatic replies reach its server.
func (s *Store) SetAutoReplyPath(ctx context.Context, account string, p model.AutoReplyPath) error {
	return s.write(ctx, "set auto reply path", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO auto_replies (account, path) VALUES (?, ?)
			ON CONFLICT (account) DO UPDATE SET path = excluded.path`, account, string(p))
		return err
	})
}
