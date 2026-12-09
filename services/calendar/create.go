// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"net/url"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// createTarget is where a create goes, with which UID, and the object it starts from.
type createTarget struct {
	href     *url.URL
	uid      string
	calendar ical.Component
}

// createTarget is the create's href, UID and starting object: kept from an earlier send, else
// chosen and kept now. False when there is nothing to send: the change was marked failed, or a
// newer edit overtook it.
func (s *Syncer) createTarget(ctx context.Context, change queued, calendars []model.CalendarInfo) (createTarget, bool, error) {
	keptHref, keptICS, ok, err := s.store.EventCreateTarget(ctx, change.Event)
	if err != nil {
		return createTarget{}, false, storeErr(err)
	}
	if ok {
		href, perr := url.Parse(keptHref)
		calendar, uid, parsed := parseWithUID(keptICS)
		if perr == nil && parsed {
			return createTarget{href: href, uid: uid, calendar: calendar}, true, nil
		}
	}
	if len(change.Edits) == 0 || change.Edits[0].Kind != model.EditCreate {
		return createTarget{}, false, s.failed(ctx, change)
	}
	var home *url.URL
	for _, c := range calendars {
		if c.ID == change.Calendar {
			if f, ok := folder(c.Href); ok {
				home = f
			}
			break
		}
	}
	if home == nil {
		return createTarget{}, false, s.failed(ctx, change)
	}
	made := Apply(change.Edits[0], nil, "", s.account.OwnEmails())
	found := Series(made)
	if len(found) == 0 {
		return createTarget{}, false, s.failed(ctx, change)
	}
	uid := found[0].UID
	href, err := home.Parse(newEventName(s.account.CalDAV, uid))
	if err != nil {
		return createTarget{}, false, s.failed(ctx, change)
	}
	err = s.store.SetEventCreateTarget(ctx, change.Event, href.String(), ical.Write(made))
	if errors.Is(err, store.ErrNoSuchEvent) {
		return createTarget{}, false, nil
	}
	if err != nil {
		return createTarget{}, false, storeErr(err)
	}
	return createTarget{href: href, uid: uid, calendar: made}, true, nil
}

// sendCreate sends a create to the place and with the UID chosen at its first send
// (If-None-Match: *), unless the server holds its own copy of the invitation already
// (adoptsServerCopy). An answer to be sent goes as a second write (createStart). Refused there because it is already on the server: when the object there is
// ours (an earlier send whose answer was lost, perhaps edited since by another client) the
// owner's later edits go over the server's copy, merged field by field, never our first one, and
// with none the server's copy is kept as it is; another object there fails the change.
func (s *Syncer) sendCreate(ctx context.Context, change queued, calendars []model.CalendarInfo, client *dav.CalDAV) error {
	target, ok, err := s.createTarget(ctx, change, calendars)
	if err != nil || !ok {
		return err
	}
	if adopted, err := s.adoptsServerCopy(ctx, change, target, calendars, client); err != nil || adopted {
		return err
	}
	later := change.Edits[1:]
	schedules, err := s.store.ServerSchedules(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	start, sendsAnswer := createStart(later, target.calendar, schedules)
	edited := start
	if !sendsAnswer {
		edited = s.written(later, &start, target.uid)
	}
	data := ical.Write(edited)
	answer, err := client.Put(ctx, target.href, data, "")
	if errors.Is(err, dav.ErrPreconditionFailed) {
		server, err := s.fetch(ctx, target.href, client)
		if err != nil {
			return err
		}
		if server.found == nil {
			return s.failed(ctx, change)
		}
		held, uid, ok := parseWithUID(server.found.Data)
		if !ok || uid != target.uid {
			return s.failed(ctx, change)
		}
		if len(later) == 0 {
			found := dav.PutAnswer{ETag: server.found.ETag, ScheduleTag: server.found.ScheduleTag}
			return s.sent(ctx, change, target.href, found, server.found.Data, client)
		}
		merged := s.merging(later, target.calendar, held, target.uid)
		return s.put(ctx, merged, target.href, server.found.ETag, change, client, false)
	}
	if err != nil {
		return s.refused(ctx, err, change, target.href, client)
	}
	if !sendsAnswer {
		return s.sent(ctx, change, target.href, answer, data, client)
	}
	// With its ETag unknown, or moved on since, the next round finds the create there and writes
	// the answer over it.
	etag := s.landedETag(ctx, answer, target.href, client)
	if etag == "" {
		return nil
	}
	return s.put(ctx, s.written(later, &start, target.uid), target.href, etag, change, client, true)
}
