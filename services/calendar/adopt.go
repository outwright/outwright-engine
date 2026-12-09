// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"net/url"
	"slices"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Never two copies of one meeting on the server: the engine's own copy of an invitation is
// created only when the server holds none of its UID.

// adoptsServerCopy looks, before the create of the engine's own copy of an invitation, for the
// server's copy of the same UID in any of the account's writable calendars (a read-only one's
// copy is someone else's), other than at the create's own place (an earlier send of ours, which
// the create's 412 handles). When there is one it is stored as the event with its ETag and
// Schedule-Tag, and the engine's copy gives way to it: the owner's answer and reminder are queued
// onto the server's copy, the queued create becomes a delete of a place the server never had.
// True when the create is not to be sent.
func (s *Syncer) adoptsServerCopy(ctx context.Context, change queued, target createTarget, calendars []model.CalendarInfo, client *dav.CalDAV) (bool, error) {
	if app, err := s.isAppCopy(ctx, change.Event); err != nil || !app {
		return false, err
	}
	for _, c := range calendars {
		if c.IsReadOnly {
			continue
		}
		home, ok := folder(c.Href)
		if !ok {
			continue
		}
		found, err := client.EventsWithUID(ctx, home, target.uid)
		if err != nil {
			return false, davErr(err)
		}
		for _, object := range found {
			if samePlace(object.Href, target.href) {
				continue
			}
			series, ok := seriesOf(object.Data, target.uid)
			if !ok {
				continue
			}
			if err := s.adopt(ctx, c.ID, object, series); err != nil {
				return false, err
			}
			// Stored nothing (no occurrence in the window, say): still never a second copy.
			taken, ok, err := s.store.InvitationEvent(ctx, s.account.ID, target.uid)
			if err != nil {
				return false, storeErr(err)
			}
			if ok && taken == change.Event {
				if err := s.failed(ctx, change); err != nil {
					return false, err
				}
			}
			return true, nil
		}
	}
	return false, nil
}

// adoptsScheduledCopy looks, after an answer written onto the engine's own copy of an invitation
// whose replies the engine sends (RouteApp) and before its REPLY is queued, for the server's
// scheduled copy of the same UID in any of the account's writable calendars, other than at href.
// When there is one it is stored as the event, and the answer is queued onto it, so the server
// answers the organiser and the engine mails nothing. True when the engine's REPLY is not to be
// queued: an answer was queued onto the server's copy.
func (s *Syncer) adoptsScheduledCopy(ctx context.Context, change queued, uid string, href *url.URL, route ReplyRoute, client *dav.CalDAV) (bool, error) {
	owed := slices.ContainsFunc(change.Edits, func(e model.EventEdit) bool { return e.Kind == model.EditRespond && e.SendReply })
	if !owed || route != RouteApp {
		return false, nil
	}
	if app, err := s.isAppCopy(ctx, change.Event); err != nil || !app {
		return false, err
	}
	calendars, err := s.store.Calendars(ctx, s.account.ID)
	if err != nil {
		return false, storeErr(err)
	}
	for _, c := range calendars {
		if c.IsReadOnly {
			continue
		}
		home, ok := folder(c.Href)
		if !ok {
			continue
		}
		found, err := client.EventsWithUID(ctx, home, uid)
		if err != nil {
			return false, davErr(err)
		}
		for _, object := range found {
			if object.ScheduleTag == "" || samePlace(object.Href, href) {
				continue
			}
			series, ok := seriesOf(object.Data, uid)
			if !ok {
				continue
			}
			if err := s.adopt(ctx, c.ID, object, series); err != nil {
				return false, err
			}
			// Stored as another event, and the engine copy's answer went over to it.
			taken, ok, err := s.store.InvitationEvent(ctx, s.account.ID, uid)
			if err != nil {
				return false, storeErr(err)
			}
			if !ok || taken == change.Event {
				return false, nil
			}
			return s.answered(ctx, taken, change)
		}
	}
	return false, nil
}

// answered is whether the server's copy taken has an answer queued: the one the merge carried
// over, else the owed answers of change, which just landed on the engine's copy and so are the
// owner's latest, queued here (a copy that holds another answer already keeps it in the merge).
func (s *Syncer) answered(ctx context.Context, taken model.EventID, change queued) (bool, error) {
	pending, err := s.store.PendingEventChanges(ctx, s.account.ID)
	if err != nil {
		return false, storeErr(err)
	}
	for _, p := range pending {
		if p.Event == taken && slices.ContainsFunc(p.Edits, isAnswer) {
			return true, nil
		}
	}
	queuedOne := false
	for _, e := range change.Edits {
		// A comment carried onto a copy the server schedules is not sent: the server writes that REPLY.
		if e.Kind != model.EditRespond || !e.SendReply {
			continue
		}
		err := s.store.Respond(ctx, taken, e.Response, e.Scope, true, e.Comment)
		switch {
		case errors.Is(err, store.ErrReadOnly) || errors.Is(err, store.ErrNoSuchEvent):
			continue
		case err != nil:
			return false, storeErr(err)
		}
		queuedOne = true
	}
	return queuedOne, nil
}

// adopt stores the server's object as the event of the calendar.
func (s *Syncer) adopt(ctx context.Context, cal model.CalendarID, object dav.Resource, series model.EventSeries) error {
	_, err := s.store.UpsertRemoteEvent(ctx, store.RemoteEvent{Calendar: cal, Href: object.Href.String(), ETag: object.ETag,
		ICS: object.Data, Series: series, ScheduleTag: object.ScheduleTag}, s.span())
	return storeErr(err)
}

func (s *Syncer) isAppCopy(ctx context.Context, id model.EventID) (bool, error) {
	origin, ok, err := s.store.EventOrigin(ctx, id)
	if err != nil {
		return false, storeErr(err)
	}
	return ok && origin == model.OriginApp, nil
}

// seriesOf is the series of uid in the calendar object data.
func seriesOf(data []byte, uid string) (model.EventSeries, bool) {
	c, err := ical.Read(data)
	if err != nil {
		return model.EventSeries{}, false
	}
	for _, s := range Series(c) {
		if s.UID == uid {
			return s, true
		}
	}
	return model.EventSeries{}, false
}

// samePlace is whether two addresses name one object.
func samePlace(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Path == b.Path
}
