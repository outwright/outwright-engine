// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// DiscardFailedChange puts an event back to the server's version, read from the object the store
// keeps: the owner gives up a change the server did not take, so the server's version comes back
// and the change goes. An event the server never had goes too.
func DiscardFailedChange(ctx context.Context, s *store.Store, id model.EventID) error {
	held, err := s.ServerEvent(ctx, id)
	if err != nil {
		return err
	}
	var series *model.EventSeries
	if held != nil {
		if read, err := EventFrom(held); err == nil {
			series = &read
		}
	}
	return s.RestoreEventServerVersion(ctx, id, series)
}
