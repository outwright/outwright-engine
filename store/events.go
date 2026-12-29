// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// RemoteEvent is a calendar object as the server has it: its address, tag, bytes, the series read
// from them, and the Schedule-Tag it came with ("" for none).
type RemoteEvent struct {
	Calendar    model.CalendarID
	Href, ETag  string
	ICS         []byte
	Series      model.EventSeries
	ScheduleTag string
}

// RemoteEventETags is href to ETag of every calendar object of the calendar the server has (not
// one only created here).
func (s *Store) RemoteEventETags(ctx context.Context, cal model.CalendarID) (map[string]string, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT href, etag FROM event WHERE calendar = ? AND href IS NOT NULL LIMIT ?`, int64(cal), maxRows*10)
	if err != nil {
		return nil, wrap("remote event tags", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var href string
		var etag sql.NullString
		if err := rows.Scan(&href, &etag); err != nil {
			return nil, wrap("remote event tags", err)
		}
		out[href] = etag.String
	}
	return out, wrap("remote event tags", rows.Err())
}

// UpsertRemoteEvent stores a calendar object as the server has it, with its occurrences in the
// window, which becomes the one laid out in. One with no occurrence in the window is not kept. An
// event with an unsettled change is left alone: false. The organiser's change from mail is kept
// over a server copy older than it. The app's own copy of the same invitation (same account and
// UID, another address) gives way to it.
func (s *Store) UpsertRemoteEvent(ctx context.Context, e RemoteEvent, w Window) (bool, error) {
	kept := true
	err := s.write(ctx, "upsert remote event", func(tx execer) error {
		var account sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT account FROM calendar WHERE id = ?`, int64(e.Calendar)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchCalendar
		}
		if err != nil {
			return err
		}
		if err := w.save(ctx, tx); err != nil {
			return err
		}
		var (
			id                      int64
			pending, conflict, held sql.NullString
			applied                 []byte
			changeFailed, found     bool
		)
		err = tx.QueryRowContext(ctx, `SELECT id, pending_json, change_failed, conflict_json, applied_ics, series_json FROM event
			WHERE calendar = ? AND href = ? LIMIT 1`, int64(e.Calendar), e.Href).Scan(&id, &pending, &changeFailed, &conflict, &applied, &held)
		switch {
		case err == nil:
			found = true
			if pending.Valid || changeFailed || conflict.Valid {
				kept = false
				return nil
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if len(model.Occurrences(e.Series, w.From, w.To, w.zone())) == 0 {
			if found {
				_, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, id)
				return err
			}
			return nil
		}
		if found && applied != nil {
			if mine, ok := decodeSeries(held); ok && topSequence(e.Series) < topSequence(mine) {
				_, err := tx.ExecContext(ctx, `UPDATE event SET etag = ?, ics = ?, schedule_tag = ? WHERE id = ?`,
					e.ETag, e.ICS, nullable(e.ScheduleTag), id)
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = NULL WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if found {
			if _, err := tx.ExecContext(ctx, `UPDATE event SET etag = ?, ics = ?, schedule_tag = ? WHERE id = ?`,
				e.ETag, e.ICS, nullable(e.ScheduleTag), id); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `INSERT INTO event (account, calendar, href, etag, ics, uid, series_json, schedule_tag)
				VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`, account, int64(e.Calendar), e.Href, e.ETag, e.ICS, e.Series.UID, nullable(e.ScheduleTag))
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		}
		if err := saveSeries(ctx, tx, e.Series, id); err != nil {
			return err
		}
		if _, err := expand(ctx, tx, id, e.Series, w); err != nil {
			return err
		}
		if account.Valid {
			return mergeAppCopies(ctx, tx, id)
		}
		return nil
	})
	return kept, err
}

// RemoveRemoteEvents drops the calendar objects the server no longer has, except those with an
// unsettled change.
func (s *Store) RemoveRemoteEvents(ctx context.Context, cal model.CalendarID, hrefs []string) error {
	return s.write(ctx, "remove remote events", func(tx execer) error {
		for _, href := range hrefs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE calendar = ? AND href = ? AND NOT `+protectedEvent,
				int64(cal), href); err != nil {
				return err
			}
		}
		return nil
	})
}

// SkippedEvent is a calendar object the server listed that is not kept: one that could not be
// read (Refused), or one with no occurrence in the window, at the ETag it was read at.
type SkippedEvent struct {
	ETag    string
	Refused bool
}

// SkippedEvents is href to what was skipped of the calendar's objects.
func (s *Store) SkippedEvents(ctx context.Context, cal model.CalendarID) (map[string]SkippedEvent, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT href, etag, refused FROM event_skipped WHERE calendar = ? LIMIT ?`, int64(cal), maxRows*10)
	if err != nil {
		return nil, wrap("skipped events", err)
	}
	defer rows.Close()
	out := map[string]SkippedEvent{}
	for rows.Next() {
		var href string
		var k SkippedEvent
		if err := rows.Scan(&href, &k.ETag, &k.Refused); err != nil {
			return nil, wrap("skipped events", err)
		}
		out[href] = k
	}
	return out, wrap("skipped events", rows.Err())
}

// SetSkippedEvent remembers a calendar object that is not kept, at the ETag it was read at.
func (s *Store) SetSkippedEvent(ctx context.Context, cal model.CalendarID, href, etag string, refused bool) error {
	_, err := s.exec(ctx, `INSERT OR REPLACE INTO event_skipped (calendar, href, etag, refused) VALUES (?, ?, ?, ?)`,
		int64(cal), href, etag, refused)
	return wrap("set skipped event", err)
}

// RemoveSkippedEvents forgets skipped objects.
func (s *Store) RemoveSkippedEvents(ctx context.Context, cal model.CalendarID, hrefs []string) error {
	if len(hrefs) == 0 {
		return nil
	}
	return s.write(ctx, "remove skipped events", func(tx execer) error {
		for _, href := range hrefs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM event_skipped WHERE calendar = ? AND href = ?`, int64(cal), href); err != nil {
				return err
			}
		}
		return nil
	})
}

// RefusedEventCount is how many of the calendar's objects could not be read (malformed, or past a
// cap): they are not shown.
func (s *Store) RefusedEventCount(ctx context.Context, cal model.CalendarID) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM event_skipped WHERE calendar = ? AND refused = 1`, int64(cal)).Scan(&n)
	return n, wrap("refused event count", err)
}

// eventRow is an event with what an owner's edit needs to know of it.
type eventRow struct {
	id          int64
	account     string
	href        string
	newHref     string
	readOnly    bool
	own         []string
	hasCalDAV   bool
	series      model.EventSeries
	readable    bool
	pending     []model.EventEdit
	pendingJSON sql.NullString
	revision    int
}

// isDeleted is whether the owner's delete of the whole event is queued: it is gone from the views.
func (r eventRow) isDeleted() bool { return slices.ContainsFunc(r.pending, isWholeDelete) }

func fetchEvent(ctx context.Context, tx execer, id model.EventID) (eventRow, error) {
	var (
		r                      eventRow
		account, href, newHref sql.NullString
		series                 sql.NullString
	)
	err := tx.QueryRowContext(ctx, `SELECT e.id, e.account, e.href, e.new_href, e.series_json, e.pending_json, e.revision,
		c.is_read_only FROM event e JOIN calendar c ON c.id = e.calendar WHERE e.id = ?`, int64(id)).
		Scan(&r.id, &account, &href, &newHref, &series, &r.pendingJSON, &r.revision, &r.readOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNoSuchEvent
	}
	if err != nil {
		return r, err
	}
	r.account, r.href, r.newHref = account.String, href.String, newHref.String
	r.series, r.readable = decodeSeries(series)
	r.pending = decodeEdits(r.pendingJSON)
	if a, ok, err := accountIn(ctx, tx, r.account); err != nil {
		return r, err
	} else if ok {
		r.own, r.hasCalDAV = a.OwnEmails(), hasCalendars(a)
	} else {
		// A subscribed calendar's event: no one's to change.
		r.readOnly = true
	}
	return r, nil
}

// splitZone: splitting a range compares instants of one series only, so any fixed zone serves;
// the sync's writer uses the same one.
var splitZone = time.UTC

// applyEdit is the series after the edit; false when the edit deletes the whole event. A create
// or an organiser's change is no edit of a series that exists and leaves it as it is. own is the
// account's addresses: whose answer a respond sets.
func applyEdit(e model.EventEdit, s model.EventSeries, own []string) (model.EventSeries, bool) {
	switch e.Kind {
	case model.EditRespond:
		return changing(s, e.Scope, true, func(d model.EventDetails) model.EventDetails {
			return model.Answering(d, e.Response, own)
		}), true
	case model.EditGuestAnswer:
		next := changing(s, e.Scope, false, func(d model.EventDetails) model.EventDetails {
			if e.Joins && !slices.ContainsFunc(d.Attendees, func(a model.Attendee) bool { return strings.EqualFold(a.Email, e.Email) }) {
				d.Attendees = append(slices.Clone(d.Attendees), model.Attendee{Email: e.Email, Response: model.ResponseNeedsAction})
			}
			return model.Answering(d, e.Response, []string{e.Email})
		})
		if e.Scope.Occurrence == nil {
			// Someone joining joins every occurrence, as the writer adds them to each VEVENT.
			for i := range next.Overrides {
				d := &next.Overrides[i].Details
				if e.Joins && !slices.ContainsFunc(d.Attendees, func(a model.Attendee) bool { return strings.EqualFold(a.Email, e.Email) }) {
					d.Attendees = append(slices.Clone(d.Attendees), model.Attendee{Email: e.Email, Response: model.ResponseNeedsAction})
				}
			}
			// A series answer holds for the occurrences the guest has not answered on their own.
			for i := range next.Overrides {
				if slices.ContainsFunc(next.Overrides[i].Details.Attendees, func(a model.Attendee) bool {
					return strings.EqualFold(a.Email, e.Email) && a.Response == model.ResponseNeedsAction
				}) {
					next.Overrides[i].Details = model.Answering(next.Overrides[i].Details, e.Response, []string{e.Email})
				}
			}
		}
		return next, true
	case model.EditOwnReminder:
		return changing(s, e.Scope, false, func(d model.EventDetails) model.EventDetails {
			d.Reminder = e.Reminder
			return d
		}), true
	case model.EditUpdate:
		if e.Details == nil {
			return s, true
		}
		if e.Scope.Occurrence != nil {
			return alone(s, *e.Scope.Occurrence, &model.EventOverride{RecurrenceID: *e.Scope.Occurrence, Details: *e.Details}), true
		}
		return seriesChanged(s, *e.Details, e.Rule), true
	case model.EditDelete:
		if e.Scope.Occurrence == nil {
			return model.EventSeries{}, false
		}
		next := alone(s, *e.Scope.Occurrence, nil)
		if !slices.Contains(next.ExDates, *e.Scope.Occurrence) {
			next.ExDates = append(next.ExDates, *e.Scope.Occurrence)
		}
		return next, true
	default:
		return s, true
	}
}

// cloned is a series whose lists can be changed without changing s's.
func cloned(s model.EventSeries) model.EventSeries {
	out := s
	out.Overrides = slices.Clone(s.Overrides)
	out.ExDates = slices.Clone(s.ExDates)
	if s.Base != nil {
		base := *s.Base
		out.Base = &base
	}
	return out
}

// changing is the series with change made to the series event, or one occurrence alone. For the
// whole event the overrides change too when everyOverride (an answer holds for every occurrence),
// or when there is no series event. An occurrence the series cannot lay out is left as it is.
func changing(s model.EventSeries, scope model.EditScope, everyOverride bool, change func(model.EventDetails) model.EventDetails) model.EventSeries {
	next := cloned(s)
	if scope.Occurrence == nil {
		if next.Base != nil {
			d := change(*next.Base)
			next.Base = &d
		}
		if s.Base == nil || everyOverride {
			for i := range next.Overrides {
				next.Overrides[i].Details = change(next.Overrides[i].Details)
			}
		}
		return next
	}
	own, ok := model.OwnOverride(*scope.Occurrence, s, splitZone)
	if !ok {
		return s
	}
	own.Details = change(own.Details)
	return alone(s, *scope.Occurrence, &own)
}

// addedDates are a series' RDATEs after its start or rule changed: none once its rule is taken
// away, else each moved as the start moved, so every occurrence keeps its place in the series.
func addedDates(s model.EventSeries, d model.EventDetails, rule *model.RecurrenceRule) []model.EventTime {
	if len(s.RDates) == 0 || (s.Rule != nil && rule == nil) {
		return nil
	}
	if s.Base == nil || s.Base.Start == d.Start {
		return slices.Clone(s.RDates)
	}
	out := make([]model.EventTime, 0, len(s.RDates))
	for _, r := range s.RDates {
		moved, _ := model.Shifted(r, s.Base.Start, d.Start)
		out = append(out, moved)
	}
	return out
}

// seriesChanged is the whole series changed. A new time or rule makes every exception meaningless; a
// new title does not, and a range keeps what it changed on purpose and follows the series in the
// rest.
func seriesChanged(s model.EventSeries, d model.EventDetails, rule *model.RecurrenceRule) model.EventSeries {
	next := cloned(s)
	next.Base, next.Rule = &d, rule
	if s.Base == nil || s.Base.Start != d.Start || s.Base.End != d.End || !sameRule(s.Rule, rule) {
		next.Overrides, next.ExDates = nil, nil
		next.RDates = addedDates(s, d, rule)
		return next
	}
	old := *s.Base
	for i, o := range next.Overrides {
		if o.ThisAndFuture {
			next.Overrides[i].Details = o.Details.Following(old, d)
		}
	}
	return next
}

// sameRule compares two rules as the reader holds them.
func sameRule(a, b *model.RecurrenceRule) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return reflect.DeepEqual(a.Clamped(), b.Clamped())
}

// alone is the series with override (or none) in place of the override at t, so that occurrence
// changes or goes alone: a range it started carries on from the next occurrence.
func alone(s model.EventSeries, t model.EventTime, override *model.EventOverride) model.EventSeries {
	next := cloned(s)
	carried, carries := model.RangeAfter(t, s, splitZone)
	next.Overrides = slices.DeleteFunc(next.Overrides, func(o model.EventOverride) bool { return o.RecurrenceID == t })
	if override != nil {
		next.Overrides = append(next.Overrides, *override)
	}
	if carries {
		next.Overrides = append(next.Overrides, carried)
	}
	return next
}

// newUID is a fresh lowercase UUID for an event made here.
func newUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// CreateEvent makes an event in the calendar, shown at once and queued as a create.
func (s *Store) CreateEvent(ctx context.Context, d model.EventDetails, rule *model.RecurrenceRule, cal model.CalendarID) (model.EventID, error) {
	var id int64
	err := s.write(ctx, "create event", func(tx execer) error {
		var account sql.NullString
		var readOnly bool
		err := tx.QueryRowContext(ctx, `SELECT account, is_read_only FROM calendar WHERE id = ?`, int64(cal)).Scan(&account, &readOnly)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !account.Valid) {
			return ErrNoSuchCalendar
		}
		if err != nil {
			return err
		}
		a, ok, err := accountIn(ctx, tx, account.String)
		if err != nil {
			return err
		}
		if !ok || !hasCalendars(a) {
			return ErrNoCalDAV
		}
		if readOnly {
			return ErrReadOnly
		}
		series := model.EventSeries{UID: newUID(), Base: &d, Rule: rule}
		res, err := tx.ExecContext(ctx, `INSERT INTO event (account, calendar, uid, series_json, pending_json, revision)
			VALUES (?, ?, ?, '{}', ?, 1)`, account.String, int64(cal), series.UID,
			encodeEdits([]model.EventEdit{{Kind: model.EditCreate, Details: &d, Rule: rule}}))
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return saveAndExpand(ctx, tx, id, series)
	})
	return model.EventID(id), err
}

// UpdateEvent changes the whole series (or the single event), or one occurrence of it.
func (s *Store) UpdateEvent(ctx context.Context, id model.EventID, d model.EventDetails, rule *model.RecurrenceRule, scope model.EditScope) error {
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditUpdate, Details: &d, Rule: rule, Scope: scope})
}

// UpdateEventWithNote is UpdateEvent of the owner's meeting with a note for the guests it adds
// (a forward of the owner's own event): their invitation mail carries it.
func (s *Store) UpdateEventWithNote(ctx context.Context, id model.EventID, d model.EventDetails, rule *model.RecurrenceRule,
	scope model.EditScope, note string) error {
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditUpdate, Details: &d, Rule: rule, Scope: scope, Comment: model.EditComment(note)})
}

// DeleteEvent deletes the event, hidden until the delete is sent, or one occurrence, left out of
// the series.
func (s *Store) DeleteEvent(ctx context.Context, id model.EventID, scope model.EditScope) error {
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditDelete, Scope: scope})
}

func (s *Store) edit(ctx context.Context, id model.EventID, e model.EventEdit) error {
	return s.write(ctx, "edit event", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.isDeleted() {
			return ErrNoSuchEvent
		}
		if !r.hasCalDAV {
			return ErrNoCalDAV
		}
		if !r.readable {
			return ErrUnreadableEvent
		}
		if !allows(e, r.readOnly, r.series, r.own) {
			return ErrReadOnly
		}
		return queueEdit(ctx, tx, r, r.series, e, true)
	})
}

// queueEdit applies the edit to the series at once and queues it after the edits already queued,
// in order, so the sync sends each. The one fold: a delete of the whole event replaces what was
// queued (an event the server never had stays a queued delete without an address, which the sync
// drops without a request). settles: the edit is the owner's and settles a held conflict or failed
// change; a guest's answer from mail leaves them for the owner.
func queueEdit(ctx context.Context, tx execer, r eventRow, series model.EventSeries, e model.EventEdit, settles bool) error {
	// A newer answer (or the event going) replaces an older one whose reply could not be queued.
	switch {
	case e.Kind == model.EditRespond:
		if err := clearFailedReply(ctx, tx, r.id, &e.Scope); err != nil {
			return err
		}
		if err := keepOwnProposal(ctx, tx, r, e); err != nil {
			return err
		}
		if err := clearServerReplied(ctx, tx, r.id, e.Scope); err != nil {
			return err
		}
	case isWholeDelete(e):
		if err := clearFailedReply(ctx, tx, r.id, nil); err != nil {
			return err
		}
	}
	next, kept := applyEdit(e, series, r.own)
	if !kept {
		if _, err := tx.ExecContext(ctx, `UPDATE event SET pending_json = ?, change_failed = 0, conflict_json = NULL, attempts = 0,
			revision = revision + 1 WHERE id = ?`, encodeEdits([]model.EventEdit{{Kind: model.EditDelete}}), r.id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM occurrence WHERE event = ?`, r.id)
		return err
	}
	query := `UPDATE event SET pending_json = ?, change_failed = 0, conflict_json = NULL, attempts = 0, revision = revision + 1 WHERE id = ?`
	if !settles {
		query = `UPDATE event SET pending_json = ?, attempts = 0, revision = revision + 1 WHERE id = ?`
	}
	if _, err := tx.ExecContext(ctx, query, encodeEdits(append(slices.Clone(r.pending), e)), r.id); err != nil {
		return err
	}
	return saveAndExpand(ctx, tx, r.id, next)
}

// DropEventChange drops a queued delete of an event the server never had (no create was sent for
// it), with no request: the event goes. Nothing happens when the owner edited it since revision.
func (s *Store) DropEventChange(ctx context.Context, id model.EventID, revision int) error {
	return s.write(ctx, "drop event change", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if errors.Is(err, ErrNoSuchEvent) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.revision != revision || !r.isDeleted() {
			return nil
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, r.id)
		return err
	})
}

// ServerEvent is the calendar object as the server last gave it; nil for an event the server
// never had.
func (s *Store) ServerEvent(ctx context.Context, id model.EventID) ([]byte, error) {
	var ics []byte
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT ics FROM event WHERE id = ?`, int64(id)).Scan(&ics)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return ics, wrap("server event", err)
}

// RestoreEventServerVersion: the owner gave up a change the server did not take. The server's
// version (series, read from ServerEvent) is the event again, and the change, its failure and any
// held conflict go. An event the server never had is removed. For one it has, its tag and its
// calendar's sync token go, since the server may have changed it while the failure waited: the
// next sync fetches it again, and its object replaces what is shown (series nil when the held
// object cannot be read).
func (s *Store) RestoreEventServerVersion(ctx context.Context, id model.EventID, series *model.EventSeries) error {
	return s.write(ctx, "restore event", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.href == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, r.id)
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET pending_json = NULL, change_failed = 0, conflict_json = NULL, attempts = 0,
			new_href = NULL, new_ics = NULL, revision = revision + 1, failed_reply_json = NULL, etag = NULL WHERE id = ?`, r.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE calendar SET sync_token = NULL WHERE id = (SELECT calendar FROM event WHERE id = ?)`, r.id); err != nil {
			return err
		}
		if series == nil {
			return nil
		}
		return saveAndExpand(ctx, tx, r.id, *series)
	})
}
