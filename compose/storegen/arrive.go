// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package storegen

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// arrivalUIDs is where new mail's uids start, above any a generated folder holds.
const arrivalUIDs = 1 << 30

// Arrive writes new mail into the Inboxes of s's accounts as a sync fetching it would: a group of
// messages at a time, their rows and then their bodies, one group every pause, until ctx ends. It
// returns how many messages it wrote. It is the background sync a measurement of the owner's
// commands runs beside.
func Arrive(ctx context.Context, s *store.Store, seed int64, pause time.Duration) (int, error) {
	list, err := s.Accounts(ctx)
	if err != nil {
		return 0, fmt.Errorf("storegen: accounts: %w", err)
	}
	var ids []model.AccountID
	var owners []model.Address
	var held [][]model.FolderID
	for _, a := range list {
		folders, err := s.Folders(ctx, a.ID)
		if err != nil {
			return 0, fmt.Errorf("storegen: folders: %w", err)
		}
		for _, f := range folders {
			if f.Kind == model.FolderInbox {
				places := make([]model.FolderID, len(folders))
				places[inbox] = f.ID
				ids, owners, held = append(ids, a.ID), append(owners, model.Address{Email: a.Email}), append(held, places)
				break
			}
		}
	}
	if len(ids) == 0 {
		return 0, errors.New("storegen: no account with an Inbox to write into")
	}
	g := &generator{rnd: rand.New(rand.NewPCG(uint64(seed), 0x61727276)), seed: seed, until: time.Now(), bodies: 0.3}
	g.people = g.makePeople(300)
	uids := make([][]uint32, len(ids))
	for i := range uids {
		uids[i] = make([]uint32, len(folders))
		uids[i][inbox] = arrivalUIDs
	}
	written := 0
	for ctx.Err() == nil {
		part := g.makeMessages(chunk, ids, owners)
		for i := range part {
			// All of it new mail in the Inbox, each a mail of its own.
			part[i].folder = inbox
			part[i].row.EmailID = ""
			part[i].row.Date = time.Now().Add(-time.Duration(i) * time.Second)
			part[i].row.IsRead = false
		}
		if err := write(ctx, s, part, held, uids); err != nil {
			if ctx.Err() != nil {
				break
			}
			return written, err
		}
		written += len(part)
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
	return written, nil
}
