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
)

// The organiser's change from mail, held apart (the event's object) and written to the owner's
// copy on the server (RFC 6638 › 3.2.2.2), when the server does not take the write.

func isOrganiserChange(e model.EventEdit) bool { return e.Kind == model.EditOrganiserChange }

// organiserChangeRefused handles a write made onto the organiser's change that was refused. A
// 412 for the organiser's change itself: the server's copy moved on. As new as the organiser's
// change, the server applied it (› 4.1, an organiser on the same server): the owner's other edits
// go onto the server's copy, and with none the change is settled. Older: the organiser's change
// is written over it once. A forbidden attendee change (› 3.2.2.1): the server keeps its copy,
// the owner's other edits go onto it, and the organiser's change stays shown. A refusal for good
// of the organiser's change alone settles it, shown. False when the refusal is none of these.
func (s *Syncer) organiserChangeRefused(ctx context.Context, refusal error, change queued, href *url.URL, client *dav.CalDAV) (bool, error) {
	own, uid, ok := parseWithUID(change.object)
	if !ok {
		return false, nil
	}
	others := slices.DeleteFunc(slices.Clone(change.Edits), isOrganiserChange)
	var de *dav.Error
	if !errors.As(refusal, &de) {
		return false, nil
	}
	switch {
	case de.Kind == dav.KindPreconditionFailed && slices.ContainsFunc(change.Edits, isOrganiserChange):
		server, ok, err := s.held(ctx, href, change, client)
		if err != nil || !ok {
			return true, err
		}
		onServer, err := ical.Read(server.Data)
		if s.holdsAlready(change, server) || err != nil {
			return false, nil
		}
		switch {
		case topSequence(onServer, uid) < topSequence(own, uid):
			over := ical.KeepingOwn(own, onServer, s.account.OwnEmails())
			return true, s.put(ctx, s.written(change.Edits, &over, uid), href, server.ETag, change, client, true)
		case len(others) == 0:
			return true, storeErr(s.store.SettleOrganiserChange(ctx, change.Event, change.Revision))
		}
		return true, s.put(ctx, s.written(others, &onServer, uid), href, server.ETag, change, client, true)
	case de.Kind == dav.KindAttendeeChangeRefused:
		if len(others) == 0 {
			return true, storeErr(s.store.SettleOrganiserChange(ctx, change.Event, change.Revision))
		}
		return true, s.writeOnlyOwnEdits(ctx, others, change, href, own, uid, client)
	case de.Kind == dav.KindStatus && len(others) == 0 && refusedForGood(de.Status):
		// Refused for good (a calendar that turned read-only): the change stays shown.
		return true, storeErr(s.store.SettleOrganiserChange(ctx, change.Event, change.Revision))
	}
	return false, nil
}

// refusedForGood is a 4xx that another try will not change.
func refusedForGood(status int) bool {
	return status >= 400 && status < 500 && status != 408 && status != 423 && status != 429
}

// writeOnlyOwnEdits writes the owner's edits onto the server's copy, which refused the
// organiser's change; then the organiser's change, with those edits on it, is held and shown
// again.
func (s *Syncer) writeOnlyOwnEdits(ctx context.Context, edits []model.EventEdit, change queued, href *url.URL, own ical.Component, uid string, client *dav.CalDAV) error {
	server, ok, err := s.held(ctx, href, change, client)
	if err != nil || !ok {
		return err
	}
	onServer, err := ical.Read(server.Data)
	if err != nil {
		return s.failed(ctx, change)
	}
	data := ical.Write(s.written(edits, &onServer, uid))
	scheduled, err := s.scheduleTagSince(ctx, change, href, client)
	if err != nil {
		return err
	}
	answer, err := client.Put(ctx, href, data, server.ETag)
	if err != nil {
		var de *dav.Error
		switch {
		case !errors.As(err, &de):
			return davErr(err)
		case de.Kind == dav.KindPreconditionFailed:
			// Changed again since it was read: the next round writes over what it holds then.
			return nil
		case de.Kind == dav.KindAttendeeChangeRefused, de.Kind == dav.KindNotFound,
			de.Kind == dav.KindStatus && refusedForGood(de.Status):
			return s.failed(ctx, change)
		}
		return davErr(err)
	}
	if answer.ScheduleTag == "" {
		answer.ScheduleTag = scheduled
	}
	if err := s.sent(ctx, change, href, answer, data, client); err != nil {
		return err
	}
	kept := s.written(edits, &own, uid)
	series, ok := seriesOf(ical.Write(kept), uid)
	if !ok {
		return nil
	}
	return storeErr(s.store.HoldOrganiserChange(ctx, change.Event, ical.Write(kept), series))
}

// keepingOwn is the object a change is written onto: with the organiser's change in it, what is
// the owner's in the server's copy kept (ical.KeepingOwn).
func (s *Syncer) keepingOwn(held ical.Component, change queued) ical.Component {
	if !slices.ContainsFunc(change.Edits, isOrganiserChange) || change.ICS == nil {
		return held
	}
	server, err := ical.Read(change.ICS)
	if err != nil {
		return held
	}
	return ical.KeepingOwn(held, server, s.account.OwnEmails())
}

// topSequence is the highest SEQUENCE of the object's VEVENTs of uid; 0 for none.
func topSequence(c ical.Component, uid string) int {
	for _, series := range Series(c) {
		if series.UID != uid {
			continue
		}
		top := 0
		if series.Base != nil {
			top = series.Base.Sequence
		}
		for _, o := range series.Overrides {
			top = max(top, o.Details.Sequence)
		}
		return top
	}
	return 0
}
