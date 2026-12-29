// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM notice_mark WHERE account = ? AND kind = ?`, string(account), kind); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM notice_folder_mark WHERE account = ? AND kind = ?`, string(account), kind)
		return err
	})
}

// HasMark is whether the account has a mark of kind.
func (s *Store) HasMark(ctx context.Context, account model.AccountID, kind string) (bool, error) {
	var one int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT 1 FROM notice_mark WHERE account = ? AND kind = ?`, string(account), kind).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// MarkedAccounts is every account with a mark of kind.
func (s *Store) MarkedAccounts(ctx context.Context, kind string) ([]model.AccountID, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT account FROM notice_mark WHERE kind = ? ORDER BY account`, kind)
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

// ClaimNew is the unread mail above the account's marks of kind, in the Inbox and in every
// alerting folder (AlertFolders), oldest first, and moves each mark past every message above it,
// read ones too. Mail dated well before the account's mark was set is old mail a cut-short sync
// brought in late, and is not answered. A renumbered folder answers nothing: its mark starts again
// at its newest message, as does an alerting folder with no mark yet. Without the account's mark
// it answers nothing.
func (s *Store) ClaimNew(ctx context.Context, account model.AccountID, kind string, now time.Time) ([]model.MessageRow, error) {
	return s.claimNew(ctx, account, kind, now, func(int64) bool { return true })
}

// ClaimNewIn is ClaimNew of the folders in alone (the Inbox among them or not): the others' marks
// stay where they are, below mail not brought in.
func (s *Store) ClaimNewIn(ctx context.Context, account model.AccountID, kind string, now time.Time, in []model.FolderID) ([]model.MessageRow, error) {
	return s.claimNew(ctx, account, kind, now, func(f int64) bool { return slices.Contains(in, model.FolderID(f)) })
}

// claimNew is ClaimNew of the folders in says.
func (s *Store) claimNew(ctx context.Context, account model.AccountID, kind string, now time.Time, in func(int64) bool) ([]model.MessageRow, error) {
	var out []model.MessageRow
	err := s.write(ctx, "claim new mail", func(tx execer) error {
		out = nil
		var validity, last, markedAt int64
		err := tx.QueryRowContext(ctx, `SELECT uid_validity, last_uid, marked_at FROM notice_mark WHERE account = ? AND kind = ?`,
			string(account), kind).Scan(&validity, &last, &markedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		since := time.Unix(0, markedAt).Add(-noticeSlack).UnixNano()
		folder, inboxValidity, ok, err := inboxOf(ctx, tx, account)
		if err != nil {
			return err
		}
		ok = ok && in(folder)
		if ok && inboxValidity != validity {
			if err := markInboxNewest(ctx, tx, account, kind, now); err != nil {
				return err
			}
		} else if ok {
			rows, err := s.claimIn(ctx, tx, folder, last, since)
			if err != nil {
				return err
			}
			out = append(out, rows...)
			if _, err := tx.ExecContext(ctx, `UPDATE notice_mark SET last_uid = MAX(last_uid, (SELECT IFNULL(MAX(uid), 0)
				FROM message WHERE folder = ?)) WHERE account = ? AND kind = ?`, folder, string(account), kind); err != nil {
				return err
			}
		}
		alerting, err := alertFolders(ctx, tx, account)
		if err != nil {
			return err
		}
		for _, f := range alerting {
			if !in(f) {
				continue
			}
			rows, err := s.claimFolder(ctx, tx, account, kind, f, since, now)
			if err != nil {
				return err
			}
			out = append(out, rows...)
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
		return nil
	})
	return out, err
}

// claimFolder claims an alerting folder's new mail above its mark of kind and moves the mark; a
// folder without a mark, or renumbered since, has its mark set at its newest and answers nothing.
// Mail dated well before the folder's mark was set is not new either: a folder with no mail on the
// device when its alerts went on gets all of it from the next sync.
func (s *Store) claimFolder(ctx context.Context, tx execer, account model.AccountID, kind string, folder, since int64, now time.Time) ([]model.MessageRow, error) {
	var validity, last, markedAt int64
	marked := tx.QueryRowContext(ctx, `SELECT uid_validity, last_uid, marked_at FROM notice_folder_mark WHERE kind = ? AND folder = ?`,
		kind, folder).Scan(&validity, &last, &markedAt)
	if marked != nil && !errors.Is(marked, sql.ErrNoRows) {
		return nil, marked
	}
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT uid_validity FROM folder WHERE id = ?`, folder).Scan(&current); err != nil {
		return nil, err
	}
	if marked != nil || current != validity {
		return nil, markFolderNewest(ctx, tx, account, kind, folder, now)
	}
	since = max(since, time.Unix(0, markedAt).Add(-noticeSlack).UnixNano())
	rows, err := s.claimIn(ctx, tx, folder, last, since)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE notice_folder_mark SET last_uid = MAX(last_uid, (SELECT IFNULL(MAX(uid), 0)
		FROM message WHERE folder = ?)) WHERE kind = ? AND folder = ?`, folder, kind, folder)
	return rows, err
}

// claimIn is the folder's unread mail above last, dated since or later, oldest UID first.
func (s *Store) claimIn(ctx context.Context, tx execer, folder, last, since int64) ([]model.MessageRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+messageColumns+`, 1 FROM message m
		WHERE m.folder = ? AND m.uid > ? AND m.is_read = 0 AND m.date >= ? ORDER BY m.uid`, folder, last, since)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows, s.seal)
}

// markFolderNewest sets the folder's mark of kind at its UIDVALIDITY and highest UID, set now.
func markFolderNewest(ctx context.Context, tx execer, account model.AccountID, kind string, folder int64, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO notice_folder_mark (account, kind, folder, uid_validity, last_uid, marked_at)
		SELECT ?, ?, f.id, f.uid_validity, (SELECT IFNULL(MAX(uid), 0) FROM message WHERE folder = f.id), ? FROM folder f WHERE f.id = ?
		ON CONFLICT (kind, folder) DO UPDATE SET uid_validity = excluded.uid_validity, last_uid = excluded.last_uid,
		marked_at = excluded.marked_at`,
		string(account), kind, now.UnixNano(), folder)
	return err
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

// markNewest sets the mark at the Inbox's UIDVALIDITY and highest UID (0 with no Inbox or no mail),
// and every alerting folder's at its newest.
func markNewest(ctx context.Context, tx execer, account model.AccountID, kind string, now time.Time) error {
	if err := markInboxNewest(ctx, tx, account, kind, now); err != nil {
		return err
	}
	alerting, err := alertFolders(ctx, tx, account)
	if err != nil {
		return err
	}
	for _, f := range alerting {
		if err := markFolderNewest(ctx, tx, account, kind, f, now); err != nil {
			return err
		}
	}
	return nil
}

// markInboxNewest is markNewest of the Inbox alone.
func markInboxNewest(ctx context.Context, tx execer, account model.AccountID, kind string, now time.Time) error {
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
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT 1 FROM notice_mark k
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
