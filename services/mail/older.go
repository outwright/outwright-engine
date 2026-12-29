// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
)

const (
	// olderSpan is the first stretch looked at before the day the folder is held back to; each
	// stretch with too little in it is followed by one twice as long, and past olderSpanLimit the
	// rest is taken whole.
	olderSpan      = 30 * 24 * time.Hour
	olderSpanLimit = 50 * 365 * 24 * time.Hour
)

// allHeld is the held-since of a folder whose every message is held (Swift's distantPast).
var allHeld = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)

// Older brings in the headers of the folder's mail from before what is held, newest stretch
// first, until at least atLeast messages came or nothing older is left. It returns whether older
// mail is left on the server.
func (s *Syncer) Older(ctx context.Context, folder model.FolderID, atLeast int) (bool, error) {
	var more bool
	err := s.inTurn(ctx, RoleOwner, func(ctx context.Context, c *imap.Client) error {
		var err error
		more, err = s.older(ctx, folder, max(1, atLeast), c)
		return err
	})
	return more, err
}

func (s *Syncer) older(ctx context.Context, id model.FolderID, atLeast int, c *imap.Client) (bool, error) {
	folder, err := s.folder(ctx, id)
	if err != nil {
		return false, err
	}
	if folder.UIDValidity == 0 {
		return false, nil
	}
	status, err := c.Select(ctx, folder.Path)
	if err != nil {
		return false, imapErr(err)
	}
	if status.UIDValidity != folder.UIDValidity {
		// Renumbered: the next synchronisation starts the folder over.
		return true, nil
	}
	end, err := s.store.HeldSince(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	if end.IsZero() {
		end = s.now().Add(-syncWindow(ctx, s.store, folder.Account))
	}
	before, err := c.UIDsBetween(ctx, nil, end)
	if err != nil {
		return false, imapErr(err)
	}
	skip, err := s.notNew(ctx, id, before)
	if err != nil {
		return false, err
	}
	left := map[uint32]bool{}
	for _, uid := range freshUIDs(before, skip) {
		left[uid] = true
	}
	if len(left) == 0 {
		return false, nil
	}
	b, err := s.newRowBuilder(ctx, folder)
	if err != nil {
		return false, err
	}
	stretch, fetched := olderSpan, 0
	for {
		var start *time.Time
		if stretch <= olderSpanLimit {
			t := end.Add(-stretch)
			start = &t
		}
		found, err := c.UIDsBetween(ctx, start, end)
		if err != nil {
			return false, imapErr(err)
		}
		var wanted []uint32
		for _, uid := range found {
			if left[uid] {
				wanted = append(wanted, uid)
				delete(left, uid)
			}
		}
		slices.Sort(wanted)
		slices.Reverse(wanted)
		for part := range slices.Chunk(wanted, batch) {
			if _, err := s.storeSummaries(ctx, folder, b, part, c, false); err != nil {
				return false, err
			}
		}
		fetched += len(wanted)
		if start == nil {
			return false, storeErr(s.store.SetHeldSince(ctx, id, allHeld))
		}
		if err := s.store.SetHeldSince(ctx, id, *start); err != nil {
			return false, storeErr(err)
		}
		if len(left) == 0 {
			return false, nil
		}
		if fetched >= atLeast {
			return true, nil
		}
		end = *start
		stretch *= 2
	}
}
