// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// keep stores one calendar object as its source has it, for CalDAV and subscribed calendars
// alike (CalendarObjects.swift). One that cannot be read is remembered as refused (and counted
// for the views); one with no event, or none in the window, is remembered as skipped. An event
// with a change queued is left as it is: the queue sends it.
func keep(ctx context.Context, s *store.Store, href, etag string, data []byte, scheduleTag string, local model.CalendarID, w store.Window) error {
	parsed, err := ical.Read(data)
	if err != nil {
		return storeErr(s.SetSkippedEvent(ctx, local, href, etag, true))
	}
	found := Series(parsed)
	if len(found) == 0 || len(model.Occurrences(found[0], w.From, w.To, w.Zone)) == 0 {
		if err := s.RemoveRemoteEvents(ctx, local, []string{href}); err != nil {
			return storeErr(err)
		}
		return storeErr(s.SetSkippedEvent(ctx, local, href, etag, false))
	}
	if _, err := s.UpsertRemoteEvent(ctx, store.RemoteEvent{Calendar: local, Href: href, ETag: etag, ICS: data,
		Series: found[0], ScheduleTag: scheduleTag}, w); err != nil {
		return storeErr(err)
	}
	return storeErr(s.RemoveSkippedEvents(ctx, local, []string{href}))
}
