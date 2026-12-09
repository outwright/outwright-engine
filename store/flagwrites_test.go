// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// UpdateFlags records the flags the server says the message has; nothing is queued.
func (s *Store) UpdateFlags(ctx context.Context, message model.MessageID, read, flagged bool) error {
	_, err := s.exec(ctx, `UPDATE message SET is_read = ?, is_flagged = ? WHERE id = ?`, read, flagged, int64(message))
	return wrap("update flags", err)
}

// SetPhishing records whether the message is marked phishing (the server's $Phishing); nothing
// is queued.
func (s *Store) SetPhishing(ctx context.Context, message model.MessageID, on bool) error {
	_, err := s.exec(ctx, `UPDATE message SET is_phishing = ? WHERE id = ?`, on, int64(message))
	return wrap("set phishing", err)
}
