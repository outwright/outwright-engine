// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// graphTarget is the event being written: its id, its current ETag, Graph's version of it, and
// whether the organiser asked for answers (responseRequested; true when not said).
type graphTarget struct {
	id, etag      string
	held          model.EventSeries
	hasHeld       bool
	wantsResponse bool
}

func (s *GraphSyncer) targetOf(e graph.EventData) graphTarget {
	held, ok := GraphSeries(e.Data, s.cfg.Account.OwnEmails())
	return graphTarget{id: e.ID, etag: e.ETag, held: held, hasHeld: ok, wantsResponse: graph.WantsResponse(e.Data)}
}

// heldVersion is Graph's version of the target as a write compares against it.
func (t graphTarget) heldVersion() *GraphHeld {
	if !t.hasHeld {
		return &GraphHeld{}
	}
	return &GraphHeld{Base: t.held.Base, Rule: t.held.Rule}
}

// runQueue sends the owner's queued changes in order, with Syncer's outcomes
// (GraphCalendarSyncer+Queue.swift): a refusal for good fails the change, a 412 keeps both
// versions, the connection, the sign-in or throttling stops the queue (the rest stays queued), and
// Graph's own trouble fails a change only after serverAttempts tries. Graph answers organisers
// itself: no meeting mail is written here.
func (s *GraphSyncer) runQueue(ctx context.Context, client *graph.Client) error {
	// The queue is the owner's own: never spaced, whatever sync sends it.
	ctx = retry.Unpaced(ctx)
	pending, err := s.cfg.Store.PendingEventChanges(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	if len(pending) == 0 {
		return nil
	}
	calendars, err := s.cfg.Store.Calendars(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, change := range pending {
		err := s.send(ctx, change, calendars, client)
		if err == nil {
			continue
		}
		if !isGraphTrouble(err) || isPassing(err) {
			return err
		}
		attempts, aerr := s.cfg.Store.EventChangeAttempted(ctx, change.Event, change.Revision, failureCode(err), s.cfg.Now(), tryGap(err))
		if aerr != nil {
			return storeErr(aerr)
		}
		if attempts < serverAttempts {
			return err
		}
		if err := s.failed(ctx, change); err != nil {
			return err
		}
	}
	return nil
}

// graphMergeTries is how many times a change refused with a 412 is sent again over the server's
// newer version before it is the owner's conflict.
const graphMergeTries = 3

// send sends the change. Refused with a 412, the owner's edits are written over the server's
// newer version and sent again with its change key, when what the server changed is not what the
// edits change (Exchange moves the key on its own soon after a create, and for every guest's
// answer); only a field both changed, differently, is a conflict.
func (s *GraphSyncer) send(ctx context.Context, change store.PendingEventChange, calendars []model.CalendarInfo, client *graph.Client) error {
	err := s.sendEdits(ctx, change, calendars, client)
	for try := 0; err != nil && try < graphMergeTries; try++ {
		over, ok, merr := s.overServer(ctx, err, change, client)
		if merr != nil {
			return merr
		}
		if !ok {
			break
		}
		err = s.sendEdits(ctx, over, calendars, client)
	}
	if err != nil {
		return s.refused(ctx, err, change, client)
	}
	return nil
}

// overServer is the change after a 412 as it is sent again: its edits of the whole event written
// over the server's version as it is now, held as the version they go over. False when it is not
// a 412, the server's version cannot be read, or the server changed a field the edits change too
// (to something else).
func (s *GraphSyncer) overServer(ctx context.Context, err error, change store.PendingEventChange, client *graph.Client) (store.PendingEventChange, bool, error) {
	if k, ok := graphKind(err); !ok || k != graph.KindPreconditionFailed || wholeDelete(change.Edits) {
		return change, false, nil
	}
	own := s.cfg.Account.OwnEmails()
	base, readable := GraphSeries(change.ICS, own)
	id, hasID := graphEventID(change.Href)
	if !readable || !hasID || base.Base == nil {
		return change, false, nil
	}
	server, found, ferr := s.fetch(ctx, id, base.Rule != nil, client)
	if ferr != nil {
		return change, false, ferr
	}
	theirs, readable := GraphSeries(server.Data, own)
	if !found || !readable || theirs.Base == nil {
		return change, false, nil
	}
	edits, ok := mergedOver(change.Edits, base, theirs)
	if !ok {
		return change, false, nil
	}
	over := change
	over.ICS, over.ETag, over.Edits = server.Data, graphVersionOf(server.Data), edits
	return over, true, nil
}

// mergedOver is the owner's edits, made over base, written over theirs: each edit of the whole
// event keeps what the owner changed and takes the rest from theirs. False when both changed a
// field to different values, or the server's occurrences changed under an edit of one.
func mergedOver(edits []model.EventEdit, base, theirs model.EventSeries) ([]model.EventEdit, bool) {
	out := make([]model.EventEdit, 0, len(edits))
	for _, e := range edits {
		switch {
		case e.Kind == model.EditCreate:
			return nil, false
		case isOccurrenceEdit(e):
			if !reflect.DeepEqual(base.Overrides, theirs.Overrides) || !reflect.DeepEqual(base.Rule, theirs.Rule) {
				return nil, false
			}
		case isSeriesEdit(e) && e.Details != nil:
			if bothChanged(*base.Base, *e.Details, *theirs.Base) || ruleBothChanged(base.Rule, e.Rule, theirs.Rule) {
				return nil, false
			}
			merged := Merged(*base.Base, *e.Details, *theirs.Base)
			e.Details = &merged
			if reflect.DeepEqual(e.Rule, base.Rule) {
				e.Rule = theirs.Rule
			}
		}
		out = append(out, e)
	}
	return out, true
}

// bothChanged is whether ours and theirs each changed a field from base, to different values.
// Attendees are compared as Graph is sent them (a guest's answer is the guest's, never the
// organiser's change).
func bothChanged(base, ours, theirs model.EventDetails) bool {
	clash := func(b, o, t bool) bool { return !b && !o && !t }
	text := func(get func(model.EventDetails) string) bool {
		b, o, t := get(base), get(ours), get(theirs)
		return clash(sameText(o, b), sameText(t, b), sameText(o, t))
	}
	return text(func(d model.EventDetails) string { return d.Title }) ||
		text(func(d model.EventDetails) string { return d.Place }) ||
		text(func(d model.EventDetails) string { return d.Notes }) ||
		clash(ours.Start == base.Start && ours.End == base.End, theirs.Start == base.Start && theirs.End == base.End,
			ours.Start == theirs.Start && ours.End == theirs.End) ||
		clash(sameReminder(ours.Reminder, base.Reminder), sameReminder(theirs.Reminder, base.Reminder), sameReminder(ours.Reminder, theirs.Reminder)) ||
		clash(samePeople(ours.Attendees, base.Attendees), samePeople(theirs.Attendees, base.Attendees), samePeople(ours.Attendees, theirs.Attendees)) ||
		clash(ours.Status == base.Status, theirs.Status == base.Status, ours.Status == theirs.Status) ||
		clash(ours.ShowAs == base.ShowAs, theirs.ShowAs == base.ShowAs, ours.ShowAs == theirs.ShowAs) ||
		clash(ours.IsPrivate == base.IsPrivate, theirs.IsPrivate == base.IsPrivate, ours.IsPrivate == theirs.IsPrivate)
}

func ruleBothChanged(base, ours, theirs *model.RecurrenceRule) bool {
	return !reflect.DeepEqual(ours, base) && !reflect.DeepEqual(theirs, base) && !reflect.DeepEqual(ours, theirs)
}

func (s *GraphSyncer) sendEdits(ctx context.Context, change store.PendingEventChange, calendars []model.CalendarInfo, client *graph.Client) error {
	if wholeDelete(change.Edits) {
		return s.sendDelete(ctx, change, calendars, client)
	}
	local, ok, err := s.cfg.Store.Series(ctx, change.Event)
	if err != nil {
		return storeErr(err)
	}
	if !ok {
		return s.failed(ctx, change)
	}
	var target graphTarget
	later := change.Edits
	if id, ok := graphEventID(change.Href); ok {
		held, ok := graph.ParseEvent(change.ICS)
		if !ok {
			// Without Graph's copy an edit cannot tell what changed, nor its ETag.
			return s.failed(ctx, change)
		}
		target = s.targetOf(held)
		target.id = id
	} else {
		made, ok, err := s.create(ctx, change, local, calendars, client)
		if err != nil || !ok {
			return err
		}
		target = made
		// The create sent the series as it stands; what is left are its occurrences' edits.
		later = slices.DeleteFunc(slices.Clone(change.Edits), func(e model.EventEdit) bool { return !isOccurrenceEdit(e) })
	}
	for _, edit := range later {
		if err := s.apply(ctx, edit, &target, local, client); err != nil {
			return err
		}
	}
	return s.done(ctx, change, target.id, local.Rule != nil, client)
}

// wholeDelete is a change that deletes the whole event.
func wholeDelete(edits []model.EventEdit) bool {
	return len(edits) == 1 && edits[0].Kind == model.EditDelete && edits[0].Scope.Occurrence == nil
}

// declines is a change with a decline, of the whole event or of one occurrence.
func declines(edits []model.EventEdit) bool {
	return slices.ContainsFunc(edits, func(e model.EventEdit) bool {
		return e.Kind == model.EditRespond && e.Response == model.ResponseDeclined
	})
}

// MARK: Create

// create makes the event as the owner has it now, under the create id chosen at its first send.
// Sent before (its answer lost), the event made then is looked for by that id and brought up to
// date instead. False when the change was marked failed.
func (s *GraphSyncer) create(ctx context.Context, change store.PendingEventChange, local model.EventSeries, calendars []model.CalendarInfo, client *graph.Client) (graphTarget, bool, error) {
	place, ok, err := s.createPlace(ctx, change, calendars)
	if err != nil {
		return graphTarget{}, false, err
	}
	if !ok || local.Base == nil {
		return graphTarget{}, false, s.failed(ctx, change)
	}
	zone := s.cfg.Zone()
	if place.sentBefore {
		earlier, found, err := client.FindEvent(ctx, place.createID, place.calendar)
		if err != nil {
			return graphTarget{}, false, graphErr(err)
		}
		if found {
			held := s.targetOf(earlier)
			body := GraphBody(*local.Base, local.Rule, held.heldVersion(), zone)
			if len(body) == 0 {
				return held, true, nil
			}
			updated, err := client.UpdateEvent(ctx, earlier.ID, body, earlier.ETag)
			if err != nil {
				return graphTarget{}, false, graphErr(err)
			}
			return s.targetOf(updated), true, nil
		}
	}
	made, err := client.CreateEvent(ctx, GraphBody(*local.Base, local.Rule, nil, zone), place.createID, place.calendar)
	if err != nil {
		return graphTarget{}, false, graphErr(err)
	}
	return s.targetOf(made), true, nil
}

type graphCreatePlace struct {
	calendar   graph.Calendar
	createID   string
	sentBefore bool
}

// createPlace is where a create goes: kept from an earlier send, else chosen and kept now, as
// "<calendar path>#<create id>" in the store's create slot. False: no such calendar.
func (s *GraphSyncer) createPlace(ctx context.Context, change store.PendingEventChange, calendars []model.CalendarInfo) (graphCreatePlace, bool, error) {
	kept, _, ok, err := s.cfg.Store.EventCreateTarget(ctx, change.Event)
	if err != nil {
		return graphCreatePlace{}, false, storeErr(err)
	}
	if ok {
		path, createID, split := strings.Cut(kept, "#")
		for _, c := range calendars {
			if split && c.Href == path {
				return graphCreatePlace{calendar: graphCalendarOf(c), createID: createID, sentBefore: true}, true, nil
			}
		}
		return graphCreatePlace{}, false, nil
	}
	for _, c := range calendars {
		if c.ID != change.Calendar {
			continue
		}
		createID := newGraphCreateID()
		err := s.cfg.Store.SetEventCreateTarget(ctx, change.Event, c.Href+"#"+createID, nil)
		if errors.Is(err, store.ErrNoSuchEvent) {
			return graphCreatePlace{}, false, nil
		}
		if err != nil {
			return graphCreatePlace{}, false, storeErr(err)
		}
		return graphCreatePlace{calendar: graphCalendarOf(c), createID: createID}, true, nil
	}
	return graphCreatePlace{}, false, nil
}

// graphCalendarOf is the Graph calendar a stored one is (its href is "me/calendars/<id>").
func graphCalendarOf(c model.CalendarInfo) graph.Calendar {
	id := c.Href[strings.LastIndex(c.Href, "/")+1:]
	if unescaped, err := url.PathUnescape(id); err == nil {
		id = unescaped
	}
	return graph.Calendar{ID: id, Name: c.Name, Color: c.Color, CanEdit: !c.IsReadOnly, IsDefault: c.IsDefault}
}

// newGraphCreateID is a random UUID (RFC 9562 version 4), lower-case.
func newGraphCreateID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// MARK: Edits

// apply sends one edit: the whole event's to the event (only what differs from Graph's version),
// an occurrence's to its instance.
func (s *GraphSyncer) apply(ctx context.Context, edit model.EventEdit, target *graphTarget, local model.EventSeries, client *graph.Client) error {
	zone := s.cfg.Zone()
	switch {
	case edit.Kind == model.EditRespond || edit.Kind == model.EditOwnReminder || edit.Kind == model.EditForward:
		return s.applyInvitee(ctx, edit, target, local, client)
	case edit.Kind == model.EditUpdate && edit.Details != nil && edit.Scope.Occurrence == nil:
		body := GraphBody(*edit.Details, edit.Rule, target.heldVersion(), zone)
		if len(body) == 0 {
			return nil
		}
		updated, err := client.UpdateEvent(ctx, target.id, body, target.etag)
		if err != nil {
			return graphErr(err)
		}
		*target = s.targetOf(updated)
	case edit.Kind == model.EditUpdate && edit.Details != nil:
		instance, ok, err := s.instance(ctx, target.id, *edit.Scope.Occurrence, local.Zones, client)
		if err != nil {
			return err
		}
		if !ok {
			return graphErr(graph.ErrNotFound)
		}
		over := target.heldVersion().Base
		for _, o := range target.held.Overrides {
			if o.RecurrenceID == *edit.Scope.Occurrence {
				d := o.Details
				over = &d
			}
		}
		body := GraphBody(*edit.Details, nil, &GraphHeld{Base: over}, zone)
		if len(body) == 0 {
			return nil
		}
		if _, err := client.UpdateEvent(ctx, instance, body, ""); err != nil {
			return graphErr(err)
		}
		return s.refreshETag(ctx, target, client)
	case edit.Kind == model.EditDelete && edit.Scope.Occurrence != nil:
		// Already gone (deleted elsewhere, or by an earlier try of this change): done.
		instance, ok, err := s.instance(ctx, target.id, *edit.Scope.Occurrence, local.Zones, client)
		if err != nil || !ok {
			return err
		}
		if err := client.DeleteEvent(ctx, instance, ""); err != nil {
			return graphErr(err)
		}
		return s.refreshETag(ctx, target, client)
	}
	// A create, a delete of the whole event, a guest's answer or the organiser's change: Exchange
	// takes those itself.
	return nil
}

// refreshETag: an occurrence's change gives the series event a new version, so a whole-event edit
// after it matches that one, not the one held before.
func (s *GraphSyncer) refreshETag(ctx context.Context, target *graphTarget, client *graph.Client) error {
	fresh, ok, err := client.Event(ctx, target.id)
	if err != nil {
		return graphErr(err)
	}
	if ok {
		target.etag = fresh.ETag
	}
	return nil
}

// instance is the id of the occurrence of a series that started at at (its RECURRENCE-ID); false
// when Graph has none. An occurrence never changed has no version of its own, so its writes go
// without If-Match.
func (s *GraphSyncer) instance(ctx context.Context, series string, at model.EventTime, zones map[string]model.ZoneRules, client *graph.Client) (string, bool, error) {
	// An all-day occurrence is its date (Graph's start is that date's midnight in the event's zone,
	// as UTC, within twelve hours of midnight UTC); a timed one is its instant.
	clock := s.cfg.Zone()
	if at.IsDate() {
		clock = time.UTC
	}
	instant, ok := at.Instant(clock, zones)
	if !ok {
		return "", false, nil
	}
	found, err := client.Instances(ctx, series, instant.Add(-48*time.Hour), instant.Add(48*time.Hour))
	if err != nil {
		return "", false, graphErr(err)
	}
	within := time.Minute
	if at.IsDate() {
		within = 12*time.Hour + time.Nanosecond
	}
	for _, i := range found {
		if i.OriginalStart.Sub(instant).Abs() < within {
			return i.ID, true, nil
		}
	}
	return "", false, nil
}

// MARK: Delete

// sendDelete deletes the event. One never confirmed by Graph is looked for by its create id when
// it was sent; one Graph no longer has counts as deleted.
func (s *GraphSyncer) sendDelete(ctx context.Context, change store.PendingEventChange, calendars []model.CalendarInfo, client *graph.Client) error {
	id, etag, found := "", "", false
	if hrefID, ok := graphEventID(change.Href); ok {
		id, found = hrefID, true
		if held, ok := graph.ParseEvent(change.ICS); ok {
			etag = held.ETag
		}
	} else {
		kept, _, ok, err := s.cfg.Store.EventCreateTarget(ctx, change.Event)
		if err != nil {
			return storeErr(err)
		}
		path, createID, split := strings.Cut(kept, "#")
		for _, c := range calendars {
			if ok && split && c.Href == path {
				made, there, err := client.FindEvent(ctx, createID, graphCalendarOf(c))
				if err != nil {
					return graphErr(err)
				}
				id, etag, found = made.ID, made.ETag, there
			}
		}
	}
	if found {
		if err := client.DeleteEvent(ctx, id, etag); err != nil {
			return graphErr(err)
		}
	}
	return storeErr(s.cfg.Store.DropEventChange(ctx, change.Event, change.Revision))
}

// MARK: Outcomes

// done: Graph took the change, and its version of the event is fetched and held.
func (s *GraphSyncer) done(ctx context.Context, change store.PendingEventChange, id string, isSeries bool, client *graph.Client) error {
	fresh, ok, err := s.fetch(ctx, id, isSeries, client)
	if err != nil {
		return err
	}
	series, readable := GraphSeries(fresh.Data, s.cfg.Account.OwnEmails())
	if !ok || !readable {
		// Graph takes a declined meeting out of the calendar: the answer went.
		if gone, err := s.declinedAndGone(ctx, change); gone || err != nil {
			return err
		}
		return s.failed(ctx, change)
	}
	return storeErr(s.cfg.Store.EventChangeDone(ctx, change.Event, store.EventDone{Revision: change.Revision,
		Href: graphEventHref(id), ETag: graphVersionOf(fresh.Data), ICS: fresh.Data, Series: series}))
}

// refused handles a refused write: a 412 keeps both versions (a delete of an event Graph no longer
// has is done), a 404 fails an update and finishes a delete, a refusal for good fails the change;
// anything else is returned.
func (s *GraphSyncer) refused(ctx context.Context, err error, change store.PendingEventChange, client *graph.Client) error {
	k, ok := graphKind(err)
	switch {
	case !ok:
		return err
	case k == graph.KindPreconditionFailed:
		held, _ := GraphSeries(change.ICS, nil)
		id, hasID := graphEventID(change.Href)
		var server graph.EventData
		var found bool
		if hasID {
			var ferr error
			if server, found, ferr = s.fetch(ctx, id, held.Rule != nil, client); ferr != nil {
				return ferr
			}
		}
		series, readable := GraphSeries(server.Data, s.cfg.Account.OwnEmails())
		if !found || !readable {
			if wholeDelete(change.Edits) {
				return storeErr(s.cfg.Store.DropEventChange(ctx, change.Event, change.Revision))
			}
			return s.failed(ctx, change)
		}
		return storeErr(s.cfg.Store.EventChangeConflicted(ctx, change.Event,
			store.ServerEvent{ETag: graphVersionOf(server.Data), ICS: server.Data, Series: series}))
	case k == graph.KindNotFound && wholeDelete(change.Edits):
		return storeErr(s.cfg.Store.DropEventChange(ctx, change.Event, change.Revision))
	case k == graph.KindNotFound && declines(change.Edits):
		// The meeting (or the occurrence) gone before the decline came: nothing is left to decline.
		if gone, err := s.declinedAndGone(ctx, change); gone || err != nil {
			return err
		}
		return s.failed(ctx, change)
	case graphRefusedForGood(err):
		return s.failed(ctx, change)
	}
	return err
}

// declinedAndGone: a change with a decline whose meeting Graph no longer holds is done, as the
// owner has it; the next sync takes the event (or the occurrence) away. False when it is not such
// a change.
func (s *GraphSyncer) declinedAndGone(ctx context.Context, change store.PendingEventChange) (bool, error) {
	if !declines(change.Edits) || change.Href == "" || change.ICS == nil {
		return false, nil
	}
	local, ok, err := s.cfg.Store.Series(ctx, change.Event)
	if err != nil || !ok {
		return false, storeErr(err)
	}
	return true, storeErr(s.cfg.Store.EventChangeDone(ctx, change.Event, store.EventDone{Revision: change.Revision,
		Href: change.Href, ETag: change.ETag, ICS: change.ICS, Series: local}))
}

func (s *GraphSyncer) failed(ctx context.Context, change store.PendingEventChange) error {
	return storeErr(s.cfg.Store.EventChangeFailed(ctx, change.Event, change.Revision))
}

// graphVersionOf is an event's version as the listing tells it: its change key, with its
// exceptions' ids and keys.
func graphVersionOf(data []byte) string {
	var object map[string]any
	if json.Unmarshal(data, &object) != nil {
		return ""
	}
	key, _ := object["changeKey"].(string)
	if _, ok := object["recurrence"].(map[string]any); !ok {
		return key
	}
	var exceptions []string
	list, _ := object["exceptionOccurrences"].([]any)
	for _, e := range list {
		entry, _ := e.(map[string]any)
		if id, ok := entry["id"].(string); ok {
			k, _ := entry["changeKey"].(string)
			exceptions = append(exceptions, id+":"+k)
		}
	}
	slices.Sort(exceptions)
	return strings.Join(append([]string{key}, exceptions...), "|")
}
