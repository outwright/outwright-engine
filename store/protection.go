// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// SetProtection keeps what the message (a draft) is asked to be sent with; nil asks for nothing.
func (s *Store) SetProtection(ctx context.Context, message model.MessageID, r *model.ProtectionRequirement) error {
	return wrap("set protection", setProtection(ctx, gatedDB{s}, message, r))
}

func setProtection(ctx context.Context, tx execer, message model.MessageID, r *model.ProtectionRequirement) error {
	var data sql.NullString
	if r != nil {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		data = sql.NullString{String: string(b), Valid: true}
	}
	res, err := tx.ExecContext(ctx, `UPDATE message SET protection = ? WHERE id = ?`, data, int64(message))
	return changed(res, err, ErrNoSuchMessage)
}

// Protection is what the message is asked to be sent with, nil for nothing. One kept that does
// not read is an error, never nothing: it would go plain.
func (s *Store) Protection(ctx context.Context, message model.MessageID) (*model.ProtectionRequirement, error) {
	var data sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT protection FROM message WHERE id = ?`, int64(message)).Scan(&data)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNoSuchMessage
	case err != nil:
		return nil, wrap("protection", err)
	case !data.Valid:
		return nil, nil
	}
	var r model.ProtectionRequirement
	if err := json.Unmarshal([]byte(data.String), &r); err != nil {
		return nil, wrap("protection", err)
	}
	return &r, nil
}
