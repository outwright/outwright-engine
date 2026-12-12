// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The marks kept apart: the app's own new-mail notices', and the pushes'.
const (
	MarkNotices = "notices"
	MarkPushes  = "pushes"
)

// noticeSlack is how long before a mark was set mail may be dated and still be new: delivery can
// be late.
const noticeSlack = time.Hour

// MarkNewest puts the account's mark of kind at its Inbox's newest message, set now: nothing there
// now is announced. It is how notifications are turned on.
func (s *Store) MarkNewest(ctx context.Context, account model.AccountID, kind string, now time.Time) error {
	return s.write(ctx, "mark newest", func(tx execer) error { return markNewest(ctx, tx, account, kind, now) })
}

// ForgetMark forgets the account's mark of kind: nothing is announced from then on.
func (s *Store) ForgetMark(ctx context.Context, account model.AccountID, kind string) error {
	return s.write(ctx, "forget mark", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM notice_mark WHERE account = ? AND kind = ?`, string(account), kind)
		return err
	})
}

// HasMark is whether the account has a mark of kind.
func (s *Store) HasMark(ctx context.Context, account model.AccountID, kind string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM notice_mark WHERE account = ? AND kind = ?`, string(account), kind).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// MarkedAccounts is every account with a mark of kind.
func (s *Store) MarkedAccounts(ctx context.Context, kind string) ([]model.AccountID, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account FROM notice_mark WHERE kind = ? ORDER BY account`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AccountID
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, model.AccountID(a))
	}
	return out, rows.Err()
}

// ClaimNewInbox is the unread Inbox mail above the account's mark of kind, oldest first, and moves
// the mark past every Inbox message above it, read ones too. Mail dated well before the mark was
// set is old mail a cut-short sync brought in late, and is not answered. A renumbered Inbox answers
// nothing: the mark starts again at its newest message. Without a mark it answers nothing.
func (s *Store) ClaimNewInbox(ctx context.Context, account model.AccountID, kind string, now time.Time) ([]model.MessageRow, error) {
	var out []model.MessageRow
	err := s.write(ctx, "claim new mail", func(tx execer) error {
		var validity, last, markedAt int64
		err := tx.QueryRowContext(ctx, `SELECT uid_validity, last_uid, marked_at FROM notice_mark WHERE account = ? AND kind = ?`,
			string(account), kind).Scan(&validity, &last, &markedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		folder, inboxValidity, ok, err := inboxOf(ctx, tx, account)
		if err != nil || !ok {
			return err
		}
		if inboxValidity != validity {
			return markNewest(ctx, tx, account, kind, now)
		}
		since := time.Unix(0, markedAt).Add(-noticeSlack).UnixNano()
		rows, err := tx.QueryContext(ctx, `SELECT `+messageColumns+`, 1 FROM message m
			WHERE m.folder = ? AND m.uid > ? AND m.is_read = 0 AND m.date >= ? ORDER BY m.uid`, folder, last, since)
		if err != nil {
			return err
		}
		if out, err = scanMessages(rows, s.seal); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE notice_mark SET last_uid = MAX(last_uid, (SELECT IFNULL(MAX(uid), 0) FROM message
			WHERE folder = ?)) WHERE account = ? AND kind = ?`, folder, string(account), kind)
		return err
	})
	return out, err
}

// inboxOf is the account's Inbox and its UIDVALIDITY; ok false when it has none yet.
func inboxOf(ctx context.Context, tx execer, account model.AccountID) (folder, validity int64, ok bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT id, uid_validity FROM folder WHERE account = ? AND kind = ? LIMIT 1`,
		string(account), string(model.FolderInbox)).Scan(&folder, &validity)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	return folder, validity, err == nil, err
}

// markNewest sets the mark at the Inbox's UIDVALIDITY and highest UID (0 with no Inbox or no mail).
func markNewest(ctx context.Context, tx execer, account model.AccountID, kind string, now time.Time) error {
	folder, validity, ok, err := inboxOf(ctx, tx, account)
	if err != nil {
		return err
	}
	var highest int64
	if ok {
		if err := tx.QueryRowContext(ctx, `SELECT IFNULL(MAX(uid), 0) FROM message WHERE folder = ?`, folder).Scan(&highest); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO notice_mark (account, kind, uid_validity, last_uid, marked_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (account, kind) DO UPDATE SET uid_validity = excluded.uid_validity, last_uid = excluded.last_uid,
		marked_at = excluded.marked_at`, string(account), kind, validity, highest, now.UnixNano())
	return err
}

// MissedByPush is whether unread Inbox mail lies above the account's pushes' mark, dated no earlier
// than the mark was set (less the slack), at or after since (the last check: older mail was looked
// at then) and before before: mail that came and whose push did not. Without a mark it is false.
func (s *Store) MissedByPush(ctx context.Context, account model.AccountID, since, before time.Time) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM notice_mark k
		JOIN folder f ON f.account = k.account AND f.kind = ? AND f.uid_validity = k.uid_validity
		JOIN message m ON m.folder = f.id
		WHERE k.account = ? AND k.kind = ? AND m.uid > k.last_uid AND m.is_read = 0
		AND m.date >= k.marked_at - ? AND m.date >= ? AND m.date < ? LIMIT 1`,
		string(model.FolderInbox), string(account), MarkPushes, int64(noticeSlack), nanosOf(since), before.UnixNano()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, wrap("missed by push", err)
	}
	return true, nil
}
