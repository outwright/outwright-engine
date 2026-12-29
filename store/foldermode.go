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

// SyncMode is how a folder is synced.
type SyncMode string

// The modes a folder may be synced in.
const (
	// ModeKept: kept up to date in the loop, its bodies fetched ahead.
	ModeKept SyncMode = "kept"
	// ModeOnOpen: synced when the owner opens it, and again while it is shown.
	ModeOnOpen SyncMode = "on_open"
	// ModeNone: never synced; reached only by a search on the server.
	ModeNone SyncMode = "none"
)

// MaxAlertFolders is the most folders besides the Inbox whose new mail the owner is told of.
const MaxAlertFolders = 10

// ErrTooManyAlerts is one alerting folder more than MaxAlertFolders.
var ErrTooManyAlerts = errors.New("store: too many folders alert")

// ErrNoSuchMode is a mode that is none of the three.
var ErrNoSuchMode = errors.New("store: no such sync mode")

// defaultModeSQL is a folder's mode in SQL (the folder as f): its own, else kept for the Inbox,
// Sent and Archive and synced when opened for every other.
const defaultModeSQL = `CASE WHEN f.sync_mode != '' THEN f.sync_mode
	WHEN f.kind IN ('inbox', 'sent', 'archive') THEN 'kept' ELSE 'on_open' END`

// notFound is missing for a row not found, else err named as the store's.
func notFound(err, missing error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return missing
	}
	return wrap("read", err)
}

// FolderSyncMode is how the folder is synced: the owner's choice, else its kind's default.
func (s *Store) FolderSyncMode(ctx context.Context, folder model.FolderID) (SyncMode, error) {
	var mode string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT `+defaultModeSQL+` FROM folder f WHERE f.id = ?`, int64(folder)).Scan(&mode)
	if err != nil {
		return "", notFound(err, ErrNoSuchFolder)
	}
	return SyncMode(mode), nil
}

// SetFolderSyncMode keeps how the folder is synced.
func (s *Store) SetFolderSyncMode(ctx context.Context, folder model.FolderID, mode SyncMode) error {
	if mode != ModeKept && mode != ModeOnOpen && mode != ModeNone {
		return ErrNoSuchMode
	}
	return s.write(ctx, "set sync mode", func(tx execer) error { return setSyncMode(ctx, tx, folder, mode) })
}

// setSyncMode is SetFolderSyncMode in tx. A folder not synced forgets its marks: mail that comes
// while it is not synced is not new when it is synced again.
func setSyncMode(ctx context.Context, tx execer, folder model.FolderID, mode SyncMode) error {
	res, err := tx.ExecContext(ctx, `UPDATE folder SET sync_mode = ? WHERE id = ?`, string(mode), int64(folder))
	if err := changed(res, err, ErrNoSuchFolder); err != nil || mode != ModeNone {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM notice_folder_mark WHERE folder = ?`, int64(folder))
	return err
}

// SetFolderAlerts keeps whether the owner is told of new mail in the folder: switched on, its
// marks start at its newest mail, so nothing already there is told; switched off, they go. One
// alerting folder past MaxAlertFolders is ErrTooManyAlerts.
func (s *Store) SetFolderAlerts(ctx context.Context, folder model.FolderID, on bool, now time.Time) error {
	return s.write(ctx, "set folder alerts", func(tx execer) error { return setAlerts(ctx, tx, folder, on, now) })
}

// setAlerts is SetFolderAlerts in tx.
func setAlerts(ctx context.Context, tx execer, folder model.FolderID, on bool, now time.Time) error {
	var account string
	var was bool
	err := tx.QueryRowContext(ctx, `SELECT account, alerts != 0 FROM folder WHERE id = ?`, int64(folder)).Scan(&account, &was)
	if err != nil {
		return notFound(err, ErrNoSuchFolder)
	}
	if on && !was {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM folder WHERE account = ? AND alerts != 0 AND kind != ?`,
			account, string(model.FolderInbox)).Scan(&n); err != nil {
			return err
		}
		if n >= MaxAlertFolders {
			return ErrTooManyAlerts
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE folder SET alerts = ? WHERE id = ?`, on, int64(folder)); err != nil {
		return err
	}
	if !on {
		_, err := tx.ExecContext(ctx, `DELETE FROM notice_folder_mark WHERE folder = ?`, int64(folder))
		return err
	}
	if was {
		return nil
	}
	kinds, err := markKinds(ctx, tx, account)
	if err != nil {
		return err
	}
	for _, k := range kinds {
		if err := markFolderNewest(ctx, tx, model.AccountID(account), k, int64(folder), now); err != nil {
			return err
		}
	}
	return nil
}

// SetFolderSync sets the folder's mode (unless "") and its alerts (unless nil) in one write: both
// are kept, or neither.
func (s *Store) SetFolderSync(ctx context.Context, folder model.FolderID, mode SyncMode, alerts *bool, now time.Time) error {
	if mode != "" && mode != ModeKept && mode != ModeOnOpen && mode != ModeNone {
		return ErrNoSuchMode
	}
	return s.write(ctx, "set folder sync", func(tx execer) error {
		if mode != "" {
			if err := setSyncMode(ctx, tx, folder, mode); err != nil {
				return err
			}
		}
		if alerts != nil {
			return setAlerts(ctx, tx, folder, *alerts, now)
		}
		return nil
	})
}

// markKinds are the kinds of mark the account has.
func markKinds(ctx context.Context, tx execer, account string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT kind FROM notice_mark WHERE account = ?`, account)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// FolderSync is how a folder is synced and whether the owner is told of its new mail.
type FolderSync struct {
	Mode   SyncMode
	Alerts bool
}

// FolderSyncs is FolderSyncMode and FolderAlerts of each of the account's folders, in one read.
func (s *Store) FolderSyncs(ctx context.Context, account model.AccountID) (map[model.FolderID]FolderSync, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT f.id, `+defaultModeSQL+`, f.alerts != 0 OR f.kind = ?
		FROM folder f WHERE f.account = ?`, string(model.FolderInbox), string(account))
	if err != nil {
		return nil, wrap("folder syncs", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[model.FolderID]FolderSync{}
	for rows.Next() {
		var id int64
		var mode string
		var alerts bool
		if err := rows.Scan(&id, &mode, &alerts); err != nil {
			return nil, wrap("folder syncs", err)
		}
		out[model.FolderID(id)] = FolderSync{Mode: SyncMode(mode), Alerts: alerts}
	}
	return out, wrap("folder syncs", rows.Err())
}

// AlertFolders are the account's folders besides the Inbox whose new mail the owner is told of
// (the watch set's folders polled), and synced at all (not ModeNone).
func (s *Store) AlertFolders(ctx context.Context, account model.AccountID) ([]model.FolderID, error) {
	ids, err := alertFolders(ctx, s.readDB(ctx), account)
	if err != nil {
		return nil, wrap("alert folders", err)
	}
	out := make([]model.FolderID, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.FolderID(id))
	}
	return out, nil
}

// alertFolders is AlertFolders read through q.
func alertFolders(ctx context.Context, q execer, account model.AccountID) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT f.id FROM folder f WHERE f.account = ? AND f.alerts != 0
		AND f.kind != ? AND `+defaultModeSQL+` != ? ORDER BY f.id`, string(account), string(model.FolderInbox), string(ModeNone))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkViews keeps which of the account's folders are views of its other folders (RFC 6154's
// \All, by path): their mail is fetched ahead last.
func (s *Store) MarkViews(ctx context.Context, account model.AccountID, paths []string) error {
	if paths == nil {
		paths = []string{}
	}
	return s.write(ctx, "mark views", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `UPDATE folder SET is_view = (path IN (SELECT value FROM json_each(?)))
			WHERE account = ?`, jsonOf(paths), string(account))
		return err
	})
}

// IsView is whether the folder is a view of the account's other folders (MarkViews).
func (s *Store) IsView(ctx context.Context, folder model.FolderID) (bool, error) {
	var on bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT is_view != 0 FROM folder WHERE id = ?`, int64(folder)).Scan(&on)
	if err != nil {
		return false, notFound(err, ErrNoSuchFolder)
	}
	return on, nil
}
