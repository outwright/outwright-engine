// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"time"
)

// MarkUnsubscribed keeps that the owner unsubscribed account from list (model.Unsubscribe's List)
// at at; one kept already keeps its first time.
func (s *Store) MarkUnsubscribed(ctx context.Context, account, list string, at time.Time) error {
	return s.write(ctx, "mark unsubscribed", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO unsubscribed (account, list, at) VALUES (?, ?, ?)
			ON CONFLICT (account, list) DO NOTHING`, account, list, at.Unix())
		return err
	})
}

// Unsubscribed is whether the owner unsubscribed account from list.
func (s *Store) Unsubscribed(ctx context.Context, account, list string) (bool, error) {
	var found int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM unsubscribed WHERE account = ? AND list = ?`, account, list).Scan(&found)
	if err != nil {
		return false, wrap("unsubscribed", err)
	}
	return found > 0, nil
}
