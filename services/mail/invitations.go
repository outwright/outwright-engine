// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Invitations in mail: a row is held as an invitation from its structure until its body settles
// it, and the Inbox's invitations get their body without being opened, so an organiser's update
// or cancellation reaches the calendar's intake (calendar.Syncer.TakeInvitations) unread.

// maxNewInvitations is the most invitations of one folder fetched for in one go.
const maxNewInvitations = 20

// mayBeInvitation is a calendar part in the message's structure whose method makes it an
// invitation message, or that names none (its body says): held as an invitation until its body
// is read and settles it.
func mayBeInvitation(parts []calendarPart) bool {
	return slices.ContainsFunc(parts, func(p calendarPart) bool {
		method := strings.ToUpper(strings.TrimSpace(p.Method))
		return method == "" || mime.CalendarPart{Method: method}.IsInvitation()
	})
}

// FetchNewInvitations fetches the bodies of the Inbox's invitations held without one: they are
// few and small. One at a time and at best: one whose body cannot be had holds back neither the
// others nor the sync it follows; a lost connection, or a server asking to come back later, stops
// it and is returned. Any other folder is left alone. It is background work after a sync: borrowed
// as a sync's, and each body kept closed, as fetching ahead keeps one.
func (s *Syncer) FetchNewInvitations(ctx context.Context, folder model.FolderID) error {
	return fetchNewInvitations(ctx, s.store, s.Account().ID, folder, func(ctx context.Context, id model.MessageID) error {
		_, err := s.takeWholeAs(ctx, id, RoleSync, keepWholeAhead)
		return err
	})
}

// fetchNewInvitations is FetchNewInvitations of the account's folder, each body fetched by fetch.
func fetchNewInvitations(ctx context.Context, st *store.Store, account model.AccountID, folder model.FolderID,
	fetch func(context.Context, model.MessageID) error) error {
	f, err := st.Folder(ctx, folder)
	if err != nil {
		return storeErr(err)
	}
	if f.Account != account || f.Kind != model.FolderInbox {
		return nil
	}
	ids, err := st.InvitationsWithoutBody(ctx, folder, maxNewInvitations)
	if err != nil {
		return storeErr(err)
	}
	for _, id := range ids {
		if err := fetch(ctx, id); err != nil && (ctx.Err() != nil || breaks(err) || asksToWait(err)) {
			return err
		}
	}
	return nil
}
