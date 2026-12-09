// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"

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
	err := s.db.QueryRowContext(ctx, `SELECT `+defaultModeSQL+` FROM folder f WHERE f.id = ?`, int64(folder)).Scan(&mode)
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
	return s.write(ctx, "set sync mode", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE folder SET sync_mode = ? WHERE id = ?`, string(mode), int64(folder))
		return changed(res, err, ErrNoSuchFolder)
	})
}

// SetFolderAlerts keeps whether the owner is told of new mail in the folder.
func (s *Store) SetFolderAlerts(ctx context.Context, folder model.FolderID, on bool) error {
	return s.write(ctx, "set folder alerts", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE folder SET alerts = ? WHERE id = ?`, on, int64(folder))
		return changed(res, err, ErrNoSuchFolder)
	})
}

// FolderSync is how a folder is synced and whether the owner is told of its new mail.
type FolderSync struct {
	Mode   SyncMode
	Alerts bool
}

// FolderSyncs is FolderSyncMode and FolderAlerts of each of the account's folders, in one read.
func (s *Store) FolderSyncs(ctx context.Context, account model.AccountID) (map[model.FolderID]FolderSync, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.id, `+defaultModeSQL+`, f.alerts != 0 OR f.kind = ?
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
	rows, err := s.db.QueryContext(ctx, `SELECT f.id FROM folder f WHERE f.account = ? AND f.alerts != 0
		AND f.kind != ? AND `+defaultModeSQL+` != ? ORDER BY f.id`, string(account), string(model.FolderInbox), string(ModeNone))
	if err != nil {
		return nil, wrap("alert folders", err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.FolderID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, wrap("alert folders", err)
		}
		out = append(out, model.FolderID(id))
	}
	return out, wrap("alert folders", rows.Err())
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
	err := s.db.QueryRowContext(ctx, `SELECT is_view != 0 FROM folder WHERE id = ?`, int64(folder)).Scan(&on)
	if err != nil {
		return false, notFound(err, ErrNoSuchFolder)
	}
	return on, nil
}
