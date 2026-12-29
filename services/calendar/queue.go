// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"reflect"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// serverAttempts is how often the server's own trouble is tolerated for one change before it is
// marked failed, its tries counted apart by syncerr.TryGap (a 5xx once an hour, other trouble once
// per ten minutes). A throttle, maintenance or a timeout never counts (syncerr.IsPassing): the
// change waits, as for the connection.
const serverAttempts = 10

// queued is one queued change of an event, as the store hands it out, with the object an edit is
// written onto (store.EventObject: what the store shows the event as).
type queued struct {
	store.PendingEventChange
	object []byte
}

// isDelete is a change that deletes the whole event.
func (c queued) isDelete() bool {
	return len(c.Edits) == 1 && c.Edits[0].Kind == model.EditDelete && c.Edits[0].Scope.Occurrence == nil
}

// serverCopy is what the server holds at an object's place: found, past the iCalendar size cap
// (there, but not read), or absent.
type serverCopy struct {
	found     *dav.Resource
	oversized bool
}

// written is what the server holds after a write.
type written struct {
	href, etag  string
	ics         []byte
	scheduleTag string
}

// runQueue sends the owner's queued changes in order. A change the server refuses for good is
// marked failed; a 412 keeps both versions; a failure of the connection, the sign-in or the
// account's setup stops the queue (the rest stays queued) and is returned. A change the server
// itself failed serverAttempts times is marked failed (kept, shown) and the queue goes on.
func (s *Syncer) runQueue(ctx context.Context, client *dav.CalDAV) error {
	// The queue is the owner's own: never spaced, whatever sync sends it.
	ctx = retry.Unpaced(ctx)
	if err := s.store.QueueOwedMeetingMails(ctx, s.account.ID); err != nil {
		return storeErr(err)
	}
	entries, err := s.store.PendingEventChanges(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	if len(entries) == 0 {
		return nil
	}
	calendars, err := s.store.Calendars(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, entry := range entries {
		object, err := s.store.EventObject(ctx, entry.Event)
		if err != nil {
			return storeErr(err)
		}
		change := queued{PendingEventChange: entry, object: object}
		err = s.send(ctx, change, calendars, client)
		if err == nil {
			continue
		}
		if !isServerTrouble(err) || isPassing(err) {
			return err
		}
		attempts, aerr := s.store.EventChangeAttempted(ctx, change.Event, change.Revision, failureCode(err), s.now(), tryGap(err))
		if aerr != nil {
			return storeErr(aerr)
		}
		if attempts < serverAttempts {
			return err
		}
		if err := s.refusedFor(ctx, change, err); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) send(ctx context.Context, change queued, calendars []model.CalendarInfo, client *dav.CalDAV) error {
	if change.Href == "" {
		if change.isDelete() {
			return s.deleteUnsent(ctx, change, client)
		}
		return s.sendCreate(ctx, change, calendars, client)
	}
	href, err := url.Parse(change.Href)
	if err != nil {
		return s.failed(ctx, change)
	}
	if change.isDelete() {
		return s.sendDelete(ctx, change, href, client)
	}
	// Onto what the owner sees: the organiser's change from mail, while the server's copy is older.
	base := change.object
	if base == nil {
		base = change.ICS
	}
	onto, uid, ok := parseWithUID(base)
	if !ok {
		// Without the server's object an edit would strip what the app does not show.
		return s.failed(ctx, change)
	}
	etag, ok, err := s.knownETag(ctx, change, href, client)
	if err != nil || !ok {
		return err
	}
	scheduled, err := s.scheduleTagSince(ctx, change, href, client)
	if err != nil {
		return err
	}
	over := s.keepingOwn(onto, change)
	return s.putTagged(ctx, s.written(change.Edits, &over, uid), href, etag, change, client, false, scheduled)
}

// written is the edits applied in order, each onto the result of the one before.
func (s *Syncer) written(edits []model.EventEdit, onto *ical.Component, uid string) ical.Component {
	result := onto
	for _, edit := range edits {
		next := Apply(edit, result, uid, s.account.OwnEmails())
		result = &next
	}
	if result == nil {
		return ical.Component{Name: "VCALENDAR"}
	}
	return *result
}

// put writes calendar at href if it still has etag ("" creates it). overCreate: the write follows
// a create that landed, or a write refused once already; refused, it is left queued for the next
// round, which writes it over what the server then holds.
func (s *Syncer) put(ctx context.Context, calendar ical.Component, href *url.URL, etag string, change queued, client *dav.CalDAV, overCreate bool) error {
	return s.putTagged(ctx, calendar, href, etag, change, client, overCreate, "")
}

// putTagged is put, with the object's Schedule-Tag read just before for a server that leaves it
// out of its answer.
func (s *Syncer) putTagged(ctx context.Context, calendar ical.Component, href *url.URL, etag string, change queued, client *dav.CalDAV, overCreate bool, scheduleTag string) error {
	data := ical.Write(calendar)
	answer, err := client.Put(ctx, href, data, etag)
	if errors.Is(err, dav.ErrPreconditionFailed) && overCreate {
		return nil
	}
	if err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	if answer.ScheduleTag == "" {
		answer.ScheduleTag = scheduleTag
	}
	return s.sent(ctx, change, href, answer, data, client)
}

// sent records a write the server took, with the Schedule-Tag it answered with. With no ETag in
// the answer (the server may have changed the object as it stored it) the object is read back.
func (s *Syncer) sent(ctx context.Context, change queued, href *url.URL, answer dav.PutAnswer, data []byte, client *dav.CalDAV) error {
	tag, scheduleTag, held := answer.ETag, answer.ScheduleTag, data
	if tag == "" {
		if fresh, err := s.fetch(ctx, href, client); err == nil && fresh.found != nil {
			tag, held = fresh.found.ETag, fresh.found.Data
			if scheduleTag == "" {
				scheduleTag = fresh.found.ScheduleTag
			}
		}
	}
	parsed, err := ical.Read(held)
	found := Series(parsed)
	if err != nil || len(found) == 0 {
		return s.failed(ctx, change)
	}
	// The write landed: a lookup that fails finds no scheduled copy, and the write is recorded.
	schedules, err := s.store.ServerSchedules(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	adopted, err := s.adoptsScheduledCopy(ctx, change, found[0].UID, href, Route(parsed, schedules), client)
	if err != nil {
		adopted = false
	}
	w := written{href: href.String(), etag: tag, ics: held, scheduleTag: scheduleTag}
	return s.done(ctx, change, w, parsed, found[0], !adopted)
}

func (s *Syncer) sendDelete(ctx context.Context, change queued, href *url.URL, client *dav.CalDAV) error {
	etag, ok, err := s.knownETag(ctx, change, href, client)
	if err != nil || !ok {
		return err
	}
	replies, err := s.repliesOnDelete(ctx, change)
	if err != nil {
		return err
	}
	if err := client.Delete(ctx, href, etag, replies); err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	return s.deleteDone(ctx, change)
}

// deleteDone: the owner's delete is done on the server, the event goes, and the guests of the
// owner's meeting get their CANCEL.
func (s *Syncer) deleteDone(ctx context.Context, change queued) error {
	mails, err := s.meetingMails(ctx, change, nil)
	if err != nil {
		return err
	}
	return storeErr(s.store.MeetingDeleteDone(ctx, change.Event, change.Revision, mails))
}

// repliesOnDelete is whether the server may answer the organiser for a delete. Never for the
// app's own copy of an invitation: it goes only because the server's copy took its place (or its
// meeting was called off), and the server would send a DECLINED for it (RFC 6638 › 8.1).
func (s *Syncer) repliesOnDelete(ctx context.Context, change queued) (bool, error) {
	origin, ok, err := s.store.EventOrigin(ctx, change.Event)
	if err != nil {
		return false, storeErr(err)
	}
	return !ok || origin != model.OriginApp, nil
}

// deleteUnsent is a delete of an event the server never confirmed. Never sent: dropped here
// without a request. Sent but unanswered: the object at the create's place is deleted if it is
// ours.
func (s *Syncer) deleteUnsent(ctx context.Context, change queued, client *dav.CalDAV) error {
	hrefText, ics, ok, err := s.store.EventCreateTarget(ctx, change.Event)
	if err != nil {
		return storeErr(err)
	}
	href, perr := url.Parse(hrefText)
	if !ok || perr != nil {
		return s.dropped(ctx, change)
	}
	server, err := s.fetch(ctx, href, client)
	if err != nil {
		return err
	}
	switch {
	case server.oversized:
		// It cannot be read, so it cannot be told to be ours: never treated as gone.
		return s.failed(ctx, change)
	case server.found == nil:
		return s.dropped(ctx, change)
	}
	_, ours, oursOK := parseWithUID(ics)
	_, theirs, theirsOK := parseWithUID(server.found.Data)
	if !oursOK || !theirsOK || ours != theirs {
		return s.dropped(ctx, change)
	}
	replies, err := s.repliesOnDelete(ctx, change)
	if err != nil {
		return err
	}
	if err := client.Delete(ctx, href, server.found.ETag, replies); err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	return s.dropped(ctx, change)
}

func (s *Syncer) dropped(ctx context.Context, change queued) error {
	return storeErr(s.store.DropEventChange(ctx, change.Event, change.Revision))
}

// knownETag is the ETag to send with an update or delete. When none is held (the server gave
// none for an object made here), the server's object stands in only if it is still what was
// sent; otherwise it is a conflict, or, if the object is gone, a failed update or a finished
// delete. False: handled.
func (s *Syncer) knownETag(ctx context.Context, change queued, href *url.URL, client *dav.CalDAV) (string, bool, error) {
	if change.ETag != "" {
		return change.ETag, true, nil
	}
	server, ok, err := s.held(ctx, href, change, client)
	if err != nil || !ok {
		return "", false, err
	}
	if bytes.Equal(server.Data, change.ICS) {
		return server.ETag, true, nil
	}
	return "", false, s.conflicted(ctx, change, server)
}

// refused handles a refused write: a 412 keeps both versions, a refusal for good (a calendar
// gone, a read-only one) marks the change failed, anything else (the connection, the server's
// trouble, the sign-in) stops the queue.
func (s *Syncer) refused(ctx context.Context, err error, change queued, href *url.URL, client *dav.CalDAV) error {
	if !bytes.Equal(change.object, change.ICS) {
		if handled, herr := s.organiserChangeRefused(ctx, err, change, href, client); handled || herr != nil {
			return herr
		}
	}
	var de *dav.Error
	if !errors.As(err, &de) {
		return davErr(err)
	}
	switch {
	case de.Kind == dav.KindPreconditionFailed && change.Href != "":
		server, ok, err := s.held(ctx, href, change, client)
		if err != nil || !ok {
			return err
		}
		// The write got there and its answer was lost (or the daemon stopped before recording
		// it): the server holds it already. Done, not a conflict.
		if s.holdsAlready(change, server) {
			return s.sent(ctx, change, href, dav.PutAnswer{ETag: server.ETag, ScheduleTag: server.ScheduleTag}, server.Data, client)
		}
		// Guests' answers alone change one ATTENDEE's PARTSTAT each: written over the server's
		// version, never the owner's conflict.
		if allGuestAnswers(change.Edits) {
			if onto, uid, ok := parseWithUID(server.Data); ok {
				return s.put(ctx, s.written(change.Edits, &onto, uid), href, server.ETag, change, client, true)
			}
		}
		return s.conflicted(ctx, change, server)
	case de.Kind == dav.KindPreconditionFailed, de.Kind == dav.KindNotFound, de.Kind == dav.KindAttendeeChangeRefused:
		return s.refusedFor(ctx, change, davErr(err))
	case de.Kind == dav.KindStatus && refusedForGood(de.Status):
		return s.refusedFor(ctx, change, davErr(err))
	}
	return davErr(err)
}

func allGuestAnswers(edits []model.EventEdit) bool {
	for _, e := range edits {
		if e.Kind != model.EditGuestAnswer {
			return false
		}
	}
	return len(edits) > 0
}

// holdsAlready is whether the server's object says what the change writes already, so a write
// whose answer was lost landed: answers and the own reminder written onto it change nothing the
// app reads, and the owner's other edits written onto what they were sent over give what it
// holds.
func (s *Syncer) holdsAlready(change queued, server *dav.Resource) bool {
	onServer, uid, ok := parseWithUID(server.Data)
	if !ok {
		return false
	}
	invitee := true
	for _, e := range change.Edits {
		switch e.Kind {
		case model.EditRespond, model.EditOwnReminder, model.EditGuestAnswer:
		default:
			invitee = false
		}
	}
	held := Series(onServer)
	if invitee {
		return reflect.DeepEqual(Series(s.written(change.Edits, &onServer, uid)), held)
	}
	if change.isDelete() {
		return false
	}
	base := change.object
	if base == nil {
		base = change.ICS
	}
	sentOver, err := ical.Read(base)
	if base == nil || err != nil {
		return false
	}
	return reflect.DeepEqual(Series(s.written(change.Edits, &sentOver, uid)), held)
}

// held is the server's object at href. Gone: a delete is done, anything else failed. Past the
// size cap (it cannot be read): the change failed, never taken for gone. False: handled.
func (s *Syncer) held(ctx context.Context, href *url.URL, change queued, client *dav.CalDAV) (*dav.Resource, bool, error) {
	server, err := s.fetch(ctx, href, client)
	switch {
	case err != nil:
		return nil, false, err
	case server.found != nil:
		return server.found, true, nil
	case server.oversized:
		return nil, false, s.failed(ctx, change)
	case change.isDelete():
		return nil, false, s.deleteDone(ctx, change)
	}
	return nil, false, s.failed(ctx, change)
}

func (s *Syncer) failed(ctx context.Context, change queued) error {
	return storeErr(s.store.EventChangeFailed(ctx, change.Event, change.Revision))
}

// refusedFor gives up a change the server refused for good (or kept refusing) with err, and tells
// Refused of it.
func (s *Syncer) refusedFor(ctx context.Context, change queued, err error) error {
	if s.onRefused != nil {
		s.onRefused(err)
	}
	return s.failed(ctx, change)
}

// conflicted keeps both versions: the server's becomes the event, the owner's edits are held
// beside it. A server version that cannot be read leaves the owner's, the change marked failed.
func (s *Syncer) conflicted(ctx context.Context, change queued, server *dav.Resource) error {
	parsed, err := ical.Read(server.Data)
	found := Series(parsed)
	if err != nil || len(found) == 0 {
		return s.failed(ctx, change)
	}
	return storeErr(s.store.EventChangeConflicted(ctx, change.Event, store.ServerEvent{ETag: server.ETag, ICS: server.Data,
		Series: found[0], ScheduleTag: server.ScheduleTag}))
}

// fetch is the server's object at href: there, past the size cap, or not there.
func (s *Syncer) fetch(ctx context.Context, href *url.URL, client *dav.CalDAV) (serverCopy, error) {
	fetched, err := client.Fetch(ctx, href.ResolveReference(&url.URL{Path: "."}), []*url.URL{href})
	if err != nil {
		return serverCopy{}, davErr(err)
	}
	if len(fetched.Found) > 0 {
		return serverCopy{found: &fetched.Found[0]}, nil
	}
	return serverCopy{oversized: len(fetched.Oversized) > 0}, nil
}

// parseWithUID is a calendar object read, with the UID of its first series.
func parseWithUID(data []byte) (ical.Component, string, bool) {
	if data == nil {
		return ical.Component{}, "", false
	}
	c, err := ical.Read(data)
	if err != nil {
		return ical.Component{}, "", false
	}
	found := Series(c)
	if len(found) == 0 {
		return ical.Component{}, "", false
	}
	return c, found[0].UID, true
}

// folder is a calendar's address as a folder (ending in a slash), so an object name resolves
// inside it.
func folder(href string) (*url.URL, bool) {
	if len(href) == 0 || href[len(href)-1] != '/' {
		href += "/"
	}
	u, err := url.Parse(href)
	return u, err == nil
}
