// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// FolderAlerts is whether the owner is told of new mail in the folder (the Inbox always is).
func (s *Store) FolderAlerts(ctx context.Context, folder model.FolderID) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT alerts != 0 OR kind = ? FROM folder WHERE id = ?`,
		string(model.FolderInbox), int64(folder)).Scan(&on)
	if err != nil {
		return false, notFound(err, ErrNoSuchFolder)
	}
	return on, nil
}
