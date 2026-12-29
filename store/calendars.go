// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on the calendars.
const (
	// maxCalendars is the most calendars of one account kept from a listing.
	maxCalendars = 100
	// maxOccurrenceRows is the most occurrences one read gives.
	maxOccurrenceRows = 20_000
	// maxFindRows is the most occurrences of one event looked through.
	maxFindRows = 5_000
	// maxSearchWords is the most bytes of an occurrence's words kept for search.
	maxSearchWords = 4_096
)

// Window is the span occurrences are laid out in, and the phone's zone they are laid out for.
type Window struct {
	From, To time.Time
	Zone     *time.Location
}

// zone is the window's zone, the phone's own when it has none.
func (w Window) zone() *time.Location {
	if w.Zone == nil {
		return time.Local
	}
	return w.Zone
}

// dayKey is yyyymmdd of an instant on the phone.
func (w Window) dayKey(t time.Time) int {
	y, m, d := t.In(w.zone()).Date()
	return y*10_000 + int(m)*100 + d
}

func (w Window) save(ctx context.Context, tx execer) error {
	for _, kv := range [][2]string{
		{"windowFrom", strconv.FormatInt(w.From.Unix(), 10)}, {"windowTo", strconv.FormatInt(w.To.Unix(), 10)},
		{"phoneZone", w.zone().String()},
	} {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO calendar_meta (key, value) VALUES (?, ?)`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// currentWindow is the window last laid out in; before any, a year back to two years ahead from
// the start of today in the phone's zone. A value that cannot be read is its default.
func currentWindow(ctx context.Context, tx execer) (Window, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM calendar_meta LIMIT 100`)
	if err != nil {
		return Window{}, err
	}
	values := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return Window{}, err
		}
		values[k] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Window{}, err
	}
	zone := time.Local
	if name, ok := values["phoneZone"]; ok {
		if loc, err := time.LoadLocation(name); err == nil {
			zone = loc
		}
	}
	y, m, d := time.Now().In(zone).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, zone)
	w := Window{From: today.AddDate(-1, 0, 0), To: today.AddDate(2, 0, 0), Zone: zone}
	if from, ok := instantOf(values["windowFrom"]); ok {
		w.From = from
	}
	if to, ok := instantOf(values["windowTo"]); ok {
		w.To = to
	}
	return w, nil
}

// instantOf is a stored instant, only when it is whole seconds.
func instantOf(text string) (time.Time, bool) {
	s, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(s, 0).UTC(), true
}

// encoded is a value as stored, in JSON; "" when it cannot be (never for the model's types).
func encoded(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// decoded reads a stored value; false when it is absent or cannot be read.
func decoded[T any](text sql.NullString) (T, bool) {
	var v T
	if !text.Valid || json.Unmarshal([]byte(text.String), &v) != nil {
		var zero T
		return zero, false
	}
	return v, true
}

// decodeEdits is the queued edits in order; none when absent or unreadable.
func decodeEdits(text sql.NullString) []model.EventEdit {
	edits, _ := decoded[[]model.EventEdit](text)
	return edits
}

func encodeEdits(edits []model.EventEdit) string { return encoded(edits) }

func decodeSeries(text sql.NullString) (model.EventSeries, bool) {
	s, ok := decoded[model.EventSeries](text)
	return s, ok && s.UID != ""
}

// lead is the series' own details: the base's, else the first override's.
func lead(s model.EventSeries) (model.EventDetails, bool) {
	if s.Base != nil {
		return *s.Base, true
	}
	if len(s.Overrides) > 0 {
		return s.Overrides[0].Details, true
	}
	return model.EventDetails{}, false
}

// topSequence is the highest SEQUENCE of the series event and its overrides.
func topSequence(s model.EventSeries) int {
	top := 0
	if s.Base != nil {
		top = s.Base.Sequence
	}
	for _, o := range s.Overrides {
		top = max(top, o.Details.Sequence)
	}
	return top
}

// isDeclined: an invitation the owner declined as a whole, the series event and every override.
// One occurrence declined alone is left out of the views, not hidden here.
func isDeclined(s model.EventSeries, own []string) bool {
	var parts []model.EventDetails
	if s.Base != nil {
		parts = append(parts, *s.Base)
	}
	for _, o := range s.Overrides {
		parts = append(parts, o.Details)
	}
	if len(parts) == 0 || !model.IsInvitation(parts[0], own) {
		return false
	}
	for _, p := range parts {
		if me, ok := model.OwnAttendee(p, own); !ok || me.Response != model.ResponseDeclined {
			return false
		}
	}
	return true
}

// canEdit is the one rule for whether the owner may change an event: the calendar is writable,
// and the account, by its addresses now (own), owns the event (model.IsOrganizer). CalDAV gives
// no privilege per object beyond the calendar's.
func canEdit(readOnly, detailed bool, organizer string, own []string) bool {
	return !readOnly && detailed && model.IsOrganizer(model.EventDetails{Organizer: organizer}, own)
}

func canEditSeries(readOnly bool, s model.EventSeries, own []string) bool {
	d, ok := lead(s)
	return canEdit(readOnly, ok, d.Organizer, own)
}

// canRespond: the owner may answer the event and keep an own reminder on it, an invitation in a
// writable calendar.
func canRespond(readOnly bool, s model.EventSeries, own []string) bool {
	d, ok := lead(s)
	return !readOnly && ok && model.IsInvitation(d, own)
}

// allows is whether the owner may queue the edit: an answer or an own reminder on an
// invitation, anything else only on an own event.
func allows(e model.EventEdit, readOnly bool, s model.EventSeries, own []string) bool {
	switch e.Kind {
	case model.EditRespond, model.EditOwnReminder, model.EditOrganiserChange, model.EditForward:
		return canRespond(readOnly, s, own)
	default:
		return canEditSeries(readOnly, s, own)
	}
}

// sameScope is whether two scopes are the same part of the event.
func sameScope(a, b model.EditScope) bool {
	if a.Occurrence == nil || b.Occurrence == nil {
		return a.Occurrence == nil && b.Occurrence == nil
	}
	return *a.Occurrence == *b.Occurrence
}

// protected is an event whose owner's change, held conflict or failed edit is not settled: the
// server must not overwrite or remove it.
const protectedEvent = "(pending_json IS NOT NULL OR conflict_json IS NOT NULL OR change_failed = 1)"

// saveSeries writes the series and what is worked out from it: its ownership, and whether the
// owner declined it all.
func saveSeries(ctx context.Context, tx execer, s model.EventSeries, id int64) error {
	var email, extra sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT a.email, `+ownAddressesColumn+` FROM event e LEFT JOIN account a ON a.id = e.account WHERE e.id = ?`, id).
		Scan(&email, &extra); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	d, detailed := lead(s)
	_, err := tx.ExecContext(ctx, `UPDATE event SET uid = ?, series_json = ?, detailed = ?, organizer = ?, hidden = ? WHERE id = ?`,
		s.UID, encoded(s), detailed, nullable(d.Organizer), isDeclined(s, ownOf(email, extra)), id)
	return err
}

// searchWords are an occurrence's words as searched: title, place, notes and its people's names
// and addresses, at most maxSearchWords bytes.
func searchWords(d model.EventDetails) string {
	parts := []string{d.Title, d.Place, d.Notes}
	for _, a := range d.Attendees {
		parts = append(parts, a.Name, a.Email)
	}
	return truncate(strings.Join(parts, " "), maxSearchWords)
}

// expand lays the series out again in the window and stores its occurrences; it returns how many.
func expand(ctx context.Context, tx execer, id int64, s model.EventSeries, w Window) (int, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM occurrence WHERE event = ?`, id); err != nil {
		return 0, err
	}
	found := model.Occurrences(s, w.From, w.To, w.zone())
	var timed, allDay int64
	for _, o := range found {
		span := o.End.Unix() - o.Start.Unix()
		if o.AllDayStart != 0 {
			allDay = max(allDay, span)
		} else {
			timed = max(timed, span)
		}
	}
	if err := keepLongest(ctx, tx, timed, allDay); err != nil {
		return 0, err
	}
	for _, o := range found {
		var recurrence, allDayStart, allDayEnd any
		if o.RecurrenceID != nil {
			recurrence = encoded(*o.RecurrenceID)
		}
		if o.AllDayStart != 0 {
			allDayStart, allDayEnd = o.AllDayStart, o.AllDayEnd
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO occurrence (event, recurrence_id_json, details_json, start_utc, end_utc,
			all_day_start, all_day_end) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, recurrence, encoded(o.Details), o.Start.Unix(), o.End.Unix(), allDayStart, allDayEnd)
		if err != nil {
			return 0, err
		}
		row, err := res.LastInsertId()
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO occurrence_fts (rowid, words) VALUES (?, ?)`, row, searchWords(o.Details)); err != nil {
			return 0, err
		}
	}
	return len(found), nil
}

// The calendar_meta keys of the longest occurrence laid out, timed and all day, in seconds: a
// range read starts its walk of the occurrences by start that far before the range.
const (
	longestTimedKey  = "longestTimed"
	longestAllDayKey = "longestAllDay"
)

// maxSpan is the longest occurrence a range read reaches back for: a span kept longer (a damaged
// value) is taken as this.
const maxSpan = 100 * 366 * 24 * time.Hour

// allDaySlack is how far an all-day occurrence's instants may lie from its days on the phone: its
// day's start in another zone.
const allDaySlack = 2 * 24 * time.Hour

// keepLongest raises the longest occurrences laid out to timed and allDay where they are longer.
func keepLongest(ctx context.Context, tx execer, timed, allDay int64) error {
	for _, kv := range []struct {
		key  string
		span int64
	}{{longestTimedKey, timed}, {longestAllDayKey, allDay}} {
		if kv.span <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_meta (key, value) VALUES (?1, CAST(?2 AS TEXT))
			ON CONFLICT (key) DO UPDATE SET value = CAST(MAX(CAST(value AS INTEGER), ?2) AS TEXT)
			WHERE CAST(value AS INTEGER) < ?2`, kv.key, kv.span); err != nil {
			return err
		}
	}
	return nil
}

// longest is the longest occurrences laid out, timed and all day, as keepLongest keeps them.
func longest(ctx context.Context, tx execer) (timed, allDay time.Duration, err error) {
	var t, a sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT (SELECT CAST(value AS INTEGER) FROM calendar_meta WHERE key = ?),
		(SELECT CAST(value AS INTEGER) FROM calendar_meta WHERE key = ?)`, longestTimedKey, longestAllDayKey).Scan(&t, &a)
	clamp := func(v sql.NullInt64) time.Duration {
		return time.Duration(min(max(v.Int64, 0), int64(maxSpan/time.Second))) * time.Second
	}
	return clamp(t), clamp(a), err
}

// saveAndExpand saves the series and lays it out in the current window.
func saveAndExpand(ctx context.Context, tx execer, id int64, s model.EventSeries) error {
	if err := saveSeries(ctx, tx, s, id); err != nil {
		return err
	}
	w, err := currentWindow(ctx, tx)
	if err != nil {
		return err
	}
	_, err = expand(ctx, tx, id, s, w)
	return err
}

// hasCalendars is whether the account's calendars come from somewhere: Graph, or a CalDAV address.
func hasCalendars(a model.Account) bool {
	return a.CalendarVia == model.CalendarViaGraph || a.CalDAV != ""
}

// hasContacts is whether the account's contacts come from somewhere: Graph, or a CardDAV address.
func hasContacts(a model.Account) bool {
	return a.ContactsVia == model.ContactsViaGraph || a.CardDAV != ""
}

// accountIn is the account in a transaction; false when it is not held or cannot be read.
func accountIn(ctx context.Context, tx execer, id string) (model.Account, bool, error) {
	var data string
	err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ? AND id NOT IN (SELECT account FROM account_leaving)`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, false, nil
	}
	if err != nil {
		return model.Account{}, false, err
	}
	a, ok := decodeAccount(data)
	return a, ok, nil
}

const calendarColumns = `c.id, c.account, c.href, c.name, c.color, c.is_read_only, c.is_default`

func scanCalendar(r scanner) (model.CalendarInfo, error) {
	var c model.CalendarInfo
	var account sql.NullString
	err := r.Scan(&c.ID, &account, &c.Href, &c.Name, &c.Color, &c.IsReadOnly, &c.IsDefault)
	c.AccountID = model.AccountID(account.String)
	return c, err
}

func (s *Store) calendarsWhere(ctx context.Context, op, query string, args ...any) ([]model.CalendarInfo, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap(op, err)
	}
	defer rows.Close()
	var out []model.CalendarInfo
	for rows.Next() {
		c, err := scanCalendar(rows)
		if err != nil {
			return nil, wrap(op, err)
		}
		out = append(out, c)
	}
	return out, wrap(op, rows.Err())
}

// Calendars is the account's calendars the server lists, by name.
func (s *Store) Calendars(ctx context.Context, account model.AccountID) ([]model.CalendarInfo, error) {
	return s.calendarsWhere(ctx, "calendars", `SELECT `+calendarColumns+` FROM calendar c WHERE c.account = ? AND c.gone = 0
		ORDER BY c.name, c.id LIMIT ?`, string(account), maxRows)
}

// AllCalendars is every account's calendars in the owner's order of accounts, then the subscribed
// ones.
func (s *Store) AllCalendars(ctx context.Context) ([]model.CalendarInfo, error) {
	return s.calendarsWhere(ctx, "all calendars", `SELECT `+calendarColumns+` FROM calendar c LEFT JOIN account a ON a.id = c.account
		WHERE c.gone = 0 AND (c.account IS NULL OR c.account NOT IN `+hiddenAccounts+`) ORDER BY c.account IS NULL, a.sort_order, a.email, c.name, c.id LIMIT ?`, maxRows)
}

// CalendarListing is a calendar as the server lists it; Color nil is the palette's.
type CalendarListing struct {
	Href, Name string
	Color      *int
	IsReadOnly bool
}

// ReplaceCalendars takes the account's calendars as the server lists them, matched by href (at
// most maxCalendars). A calendar no longer listed goes with its events, except the events with an
// unsettled change: those stay (marked failed, the change dropped) in a calendar no longer listed.
// An event the owner deleted goes with it. An account without calendars keeps none. Subscribed
// calendars are no account's and are left alone.
func (s *Store) ReplaceCalendars(ctx context.Context, account model.AccountID, listed []CalendarListing) error {
	return s.write(ctx, "replace calendars", func(tx execer) error {
		a, ok, err := accountIn(ctx, tx, string(account))
		if err != nil {
			return err
		}
		if !ok || !hasCalendars(a) {
			listed = nil
		}
		listed = listed[:min(len(listed), maxCalendars)]
		keep := map[string]bool{}
		for _, c := range listed {
			color := model.PaletteColor(account, c.Href)
			if c.Color != nil {
				color = *c.Color
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO calendar (account, href, name, color, is_read_only) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (account, href) DO UPDATE SET name = excluded.name, color = excluded.color,
				is_read_only = excluded.is_read_only, gone = 0`, string(account), c.Href, c.Name, color&0xFFFFFF, c.IsReadOnly); err != nil {
				return err
			}
			keep[c.Href] = true
		}
		known, err := idsAndHrefs(ctx, tx, `SELECT id, href FROM calendar WHERE account = ? LIMIT ?`, string(account), maxRows)
		if err != nil {
			return err
		}
		for _, k := range known {
			if keep[k.href] {
				continue
			}
			if err := dropDeletedEvents(ctx, tx, k.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE calendar = ? AND NOT `+protectedEvent, k.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE event SET change_failed = 1, pending_json = NULL
				WHERE calendar = ? AND conflict_json IS NULL`, k.id); err != nil {
				return err
			}
			if err := dropOrMarkGone(ctx, tx, "calendar", "event", "calendar", k.id); err != nil {
				return err
			}
		}
		return nil
	})
}

type idHref struct {
	id   int64
	href string
}

func idsAndHrefs(ctx context.Context, tx execer, query string, args ...any) ([]idHref, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []idHref
	for rows.Next() {
		var k idHref
		if err := rows.Scan(&k.id, &k.href); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// dropOrMarkGone removes a collection no longer listed when it holds nothing, else marks it gone.
func dropOrMarkGone(ctx context.Context, tx execer, table, items, column string, id int64) error {
	var left int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+items+` WHERE `+column+` = ?`, id).Scan(&left); err != nil {
		return err
	}
	query := `UPDATE ` + table + ` SET gone = 1 WHERE id = ?`
	if left == 0 {
		query = `DELETE FROM ` + table + ` WHERE id = ?`
	}
	_, err := tx.ExecContext(ctx, query, id)
	return err
}

// dropDeletedEvents removes the events of the calendar whose delete the owner queued.
func dropDeletedEvents(ctx context.Context, tx execer, calendar int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, pending_json FROM event WHERE calendar = ? AND pending_json IS NOT NULL LIMIT ?`,
		calendar, maxRows)
	if err != nil {
		return err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		var pending sql.NullString
		if err := rows.Scan(&id, &pending); err != nil {
			rows.Close()
			return err
		}
		if slices.ContainsFunc(decodeEdits(pending), isWholeDelete) {
			gone = append(gone, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range gone {
		if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

func isWholeDelete(e model.EventEdit) bool {
	return e.Kind == model.EditDelete && e.Scope.Occurrence == nil
}

// SetDefaultCalendar flags the calendar new events go to.
func (s *Store) SetDefaultCalendar(ctx context.Context, id model.CalendarID) error {
	return s.write(ctx, "set default calendar", func(tx execer) error {
		var found int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM calendar WHERE id = ?`, int64(id)).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchCalendar
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE calendar SET is_default = (id = ?)`, int64(id))
		return err
	})
}

// DefaultCalendar is the calendar the owner flagged, else the first writable calendar of the first
// account; false when there is none.
func (s *Store) DefaultCalendar(ctx context.Context) (model.CalendarInfo, bool, error) {
	for _, query := range []string{
		`SELECT ` + calendarColumns + ` FROM calendar c WHERE c.is_default = 1 AND c.gone = 0 AND c.is_read_only = 0 LIMIT 1`,
		`SELECT ` + calendarColumns + ` FROM calendar c JOIN account a ON a.id = c.account
			WHERE c.gone = 0 AND c.is_read_only = 0 ORDER BY a.sort_order, a.email, c.id LIMIT 1`,
	} {
		c, err := scanCalendar(s.readDB(ctx).QueryRowContext(ctx, query))
		if err == nil {
			return c, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return model.CalendarInfo{}, false, wrap("default calendar", err)
		}
	}
	return model.CalendarInfo{}, false, nil
}

// CalendarSyncToken is the calendar's last sync token; "" for none.
func (s *Store) CalendarSyncToken(ctx context.Context, id model.CalendarID) (string, error) {
	var token sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT sync_token FROM calendar WHERE id = ?`, int64(id)).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token.String, wrap("calendar sync token", err)
}

// SetCalendarSyncToken keeps the calendar's sync token; "" forgets it.
func (s *Store) SetCalendarSyncToken(ctx context.Context, id model.CalendarID, token string) error {
	_, err := s.exec(ctx, `UPDATE calendar SET sync_token = ? WHERE id = ?`, nullable(token), int64(id))
	return wrap("set calendar sync token", err)
}

// WindowListedFrom is the first day (yyyymmdd) the calendar's events have been listed from; 0
// before any listing.
func (s *Store) WindowListedFrom(ctx context.Context, id model.CalendarID) (int, error) {
	var day sql.NullInt64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT window_listed_from FROM calendar WHERE id = ?`, int64(id)).Scan(&day)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return int(day.Int64), wrap("window listed from", err)
}

// SetWindowListedFrom keeps the first day the calendar's events have been listed from.
func (s *Store) SetWindowListedFrom(ctx context.Context, id model.CalendarID, day int) error {
	_, err := s.exec(ctx, `UPDATE calendar SET window_listed_from = ? WHERE id = ?`, day, int64(id))
	return wrap("set window listed from", err)
}

// ClearCalendars removes the account's calendars and events, unsent changes with them: CalDAV was
// turned off for it (the server keeps them).
func (s *Store) ClearCalendars(ctx context.Context, account model.AccountID) error {
	_, err := s.exec(ctx, `DELETE FROM calendar WHERE account = ?`, string(account))
	return wrap("clear calendars", err)
}

// PendingEventChangeCount is how many of the account's events have changes not on the server yet.
func (s *Store) PendingEventChangeCount(ctx context.Context, account model.AccountID) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM event WHERE account = ? AND pending_json IS NOT NULL`, string(account)).Scan(&n)
	return n, wrap("pending event change count", err)
}

// ReexpandAll lays every event out again in the window, for the phone's zone, and remembers the
// day and zone it was done for.
func (s *Store) ReexpandAll(ctx context.Context, w Window, day int) error {
	return s.write(ctx, "lay out again", func(tx execer) error {
		if err := w.save(ctx, tx); err != nil {
			return err
		}
		for _, kv := range [][2]string{{"laidOutDay", strconv.Itoa(day)}, {"laidOutZone", w.zone().String()}} {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO calendar_meta (key, value) VALUES (?, ?)`, kv[0], kv[1]); err != nil {
				return err
			}
		}
		type held struct {
			id     int64
			series sql.NullString
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, series_json, pending_json FROM event LIMIT ?`, maxRows*10)
		if err != nil {
			return err
		}
		var all []held
		for rows.Next() {
			var h held
			var pending sql.NullString
			if err := rows.Scan(&h.id, &h.series, &pending); err != nil {
				rows.Close()
				return err
			}
			if !slices.ContainsFunc(decodeEdits(pending), isWholeDelete) {
				all = append(all, h)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, h := range all {
			if series, ok := decodeSeries(h.series); ok {
				if _, err := expand(ctx, tx, h.id, series, w); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// LaidOut is the day (yyyymmdd) and zone the events were last laid out for; 0 and "" before any.
func (s *Store) LaidOut(ctx context.Context) (int, string, error) {
	var day, zone sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT (SELECT value FROM calendar_meta WHERE key = 'laidOutDay'),
		(SELECT value FROM calendar_meta WHERE key = 'laidOutZone')`).Scan(&day, &zone)
	if err != nil {
		return 0, "", wrap("laid out", err)
	}
	d, _ := strconv.Atoi(day.String)
	return d, zone.String, nil
}

// occurrenceSelect reads occurrences with what a view needs of their event.
const occurrenceSelect = `SELECT o.event, o.recurrence_id_json, o.details_json, o.start_utc, o.end_utc, o.all_day_start,
	o.all_day_end, e.calendar, e.account, e.conflict_json, e.change_failed, e.failed_reply_json, e.detailed, e.organizer,
	e.origin, e.server_replied_json, c.is_read_only, a.email, ` + ownAddressesColumn + `
	FROM occurrence o JOIN event e ON e.id = o.event JOIN calendar c ON c.id = e.calendar
	LEFT JOIN account a ON a.id = e.account`

// scanEvent reads a row of occurrenceSelect; false when what is stored cannot be read.
func scanEvent(r scanner) (model.CalendarEvent, bool, error) {
	var (
		e                                                     model.CalendarEvent
		recurrence, details, conflict, failedReply, organizer sql.NullString
		account, origin, serverReplied, email, extra          sql.NullString
		start, end                                            int64
		allDayStart, allDayEnd                                sql.NullInt64
		changeFailed, detailed, readOnly                      bool
	)
	if err := r.Scan(&e.ID, &recurrence, &details, &start, &end, &allDayStart, &allDayEnd, &e.CalendarID, &account, &conflict,
		&changeFailed, &failedReply, &detailed, &organizer, &origin, &serverReplied, &readOnly, &email, &extra); err != nil {
		return e, false, err
	}
	d, ok := decoded[model.EventDetails](details)
	if !ok {
		return e, false, nil
	}
	if recurrence.Valid {
		t, ok := decoded[model.EventTime](recurrence)
		if !ok {
			return e, false, nil
		}
		e.Occurrence.RecurrenceID = &t
	}
	e.Occurrence.Details = d
	e.Occurrence.Start, e.Occurrence.End = time.Unix(start, 0).UTC(), time.Unix(end, 0).UTC()
	e.Occurrence.AllDayStart, e.Occurrence.AllDayEnd = int(allDayStart.Int64), int(allDayEnd.Int64)
	e.AccountID = model.AccountID(account.String)
	e.IsSeries = e.Occurrence.RecurrenceID != nil
	own := ownOf(email, extra)
	e.IsEditable = canEdit(readOnly, detailed, organizer.String, own)
	e.IsTentative = model.IsTentative(d, own)
	if held := decodeEdits(conflict); len(held) > 0 {
		e.Conflict, e.ConflictChanges = &held[len(held)-1], len(held)
	}
	e.ReplyFailed = failedReply.Valid
	e.ChangeFailed = changeFailed || e.ReplyFailed
	e.Origin = model.OriginServer
	if model.CopyOrigin(origin.String) == model.OriginApp {
		e.Origin = model.OriginApp
	}
	e.IsCancelled = d.Status == model.StatusCancelled
	e.IsInvitation = model.IsInvitation(d, own)
	if me, ok := model.OwnAttendee(d, own); ok {
		e.OwnResponse = &me.Response
	}
	scopes, _ := decoded[[]model.EditScope](serverReplied)
	e.ReplySentByServer = slices.ContainsFunc(scopes, func(s model.EditScope) bool {
		return s.Occurrence == nil || sameScope(s, model.EditScope{Occurrence: e.Occurrence.RecurrenceID})
	})
	return e, true, nil
}

// declinedAlone is an occurrence of an invitation the owner declined by itself: not shown.
func declinedAlone(e model.CalendarEvent) bool {
	return e.IsInvitation && e.OwnResponse != nil && *e.OwnResponse == model.ResponseDeclined
}

func scanEvents(rows *sql.Rows, shown bool) ([]model.CalendarEvent, error) {
	defer rows.Close()
	var out []model.CalendarEvent
	for rows.Next() {
		e, ok, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		if ok && !(shown && declinedAlone(e)) {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// Occurrences is the occurrences overlapping [from, to) of the calendars given (nil for all),
// all-day ones first, then by start. An all-day occurrence is in the range when one of its days
// is a day of the range on the phone. A hidden event, and an occurrence the owner declined by
// itself, is not among them.
func (s *Store) Occurrences(ctx context.Context, from, to time.Time, calendars []model.CalendarID) ([]model.CalendarEvent, error) {
	return s.OccurrencesMatching(ctx, "", from, to, calendars)
}

// OccurrencesMatching is Occurrences narrowed to those whose title, place, notes or people have
// words starting with each word of text, as SearchEvents matches (case and accents ignored): every
// occurrence in the range, a changed one under its own words. Text with no word in it is all of
// them, as Occurrences gives.
func (s *Store) OccurrencesMatching(ctx context.Context, text string, from, to time.Time, calendars []model.CalendarID) ([]model.CalendarEvent, error) {
	if calendars != nil && len(calendars) == 0 {
		return nil, nil
	}
	match, words := prefixQuery(text)
	if strings.TrimSpace(text) != "" && !words {
		return nil, nil
	}
	var out []model.CalendarEvent
	err := s.read(ctx, "occurrences", func(tx execer) error {
		w, err := currentWindow(ctx, tx)
		if err != nil {
			return err
		}
		last := to.Add(-time.Nanosecond)
		if last.Before(from) {
			last = from
		}
		timed, allDay, err := longest(ctx, tx)
		if err != nil {
			return err
		}
		filter, extra := "", []any{}
		if calendars != nil {
			calendars = calendars[:min(len(calendars), maxRows)]
			filter = " AND +e.calendar IN (" + placeholders(len(calendars)) + ")"
			for _, c := range calendars {
				extra = append(extra, int64(c))
			}
		}
		if words {
			filter += " AND +o.id IN (SELECT rowid FROM occurrence_fts WHERE occurrence_fts MATCH ?)"
			extra = append(extra, match)
		}
		// Each kind walked by start (occurrence_when), from as far before the range as the longest
		// occurrence laid out: the all-day ones first, then the timed, as the calendar shows them.
		// The all-day ones' instants are their days' in some zone, so their walk is a little wider
		// and their days decide.
		reads := []struct {
			where string
			args  []any
		}{
			{`o.all_day_start IS NOT NULL AND o.start_utc >= ? AND o.start_utc < ? AND +o.all_day_start <= ? AND +o.all_day_end > ?`,
				[]any{unixFloor(from.Add(-allDay - allDaySlack)), unixCeil(to.Add(allDaySlack)), w.dayKey(last), w.dayKey(from)}},
			{`+o.all_day_start IS NULL AND o.start_utc >= ? AND o.start_utc < ?
				AND (o.end_utc > ? OR (o.end_utc <= o.start_utc AND o.start_utc >= ?))`,
				[]any{unixFloor(from.Add(-timed)), to.Unix(), from.Unix(), from.Unix()}},
		}
		for _, r := range reads {
			rows, err := tx.QueryContext(ctx, occurrenceSelect+` WHERE `+r.where+` AND e.hidden = 0 AND `+listedEvent+filter+`
				ORDER BY o.start_utc, o.end_utc, o.event LIMIT ?`, append(append(r.args, extra...), maxOccurrenceRows-len(out))...)
			if err != nil {
				return err
			}
			got, err := scanEvents(rows, true)
			if err != nil {
				return err
			}
			if out = append(out, got...); len(out) >= maxOccurrenceRows {
				break
			}
		}
		return nil
	})
	return out, err
}

// unixFloor and unixCeil are t in Unix seconds, kept within int64 for an instant far out.
func unixFloor(t time.Time) int64 {
	if t.Before(time.Unix(math.MinInt64/2, 0)) {
		return math.MinInt64 / 2
	}
	return t.Unix()
}

func unixCeil(t time.Time) int64 {
	if t.After(time.Unix(math.MaxInt64/2, 0)) {
		return math.MaxInt64 / 2
	}
	return t.Unix()
}

// read runs body on one connection, so what it reads is one moment's.
func (s *Store) read(ctx context.Context, op string, body func(tx execer) error) error {
	if w := s.reads.Load(); w != nil {
		(*w)(op)
	}
	tx, err := s.readDB(ctx).BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return wrap(op, err)
	}
	defer func() { _ = tx.Rollback() }()
	return wrap(op, body(tx))
}

// findEvent is the occurrence of the events matching clause at occurrence (the first when nil).
func findEvent(ctx context.Context, tx execer, clause string, args []any, occurrence *model.EventTime) (model.CalendarEvent, bool, error) {
	rows, err := tx.QueryContext(ctx, occurrenceSelect+` WHERE `+clause+` ORDER BY o.start_utc, o.event LIMIT ?`, append(args, maxFindRows)...)
	if err != nil {
		return model.CalendarEvent{}, false, err
	}
	all, err := scanEvents(rows, false)
	if err != nil {
		return model.CalendarEvent{}, false, err
	}
	for _, e := range all {
		if occurrence == nil || (e.Occurrence.RecurrenceID != nil && *e.Occurrence.RecurrenceID == *occurrence) {
			return e, true, nil
		}
	}
	return model.CalendarEvent{}, false, nil
}

// Event is one occurrence of an event, the first when occurrence is nil; false when none is held.
func (s *Store) Event(ctx context.Context, id model.EventID, occurrence *model.EventTime) (model.CalendarEvent, bool, error) {
	var e model.CalendarEvent
	var ok bool
	err := s.read(ctx, "event", func(tx execer) (err error) {
		e, ok, err = findEvent(ctx, tx, "o.event = ?", []any{int64(id)}, occurrence)
		return err
	})
	return e, ok, err
}

// ownByUID is the occurrences of the account's events with a UID (two arguments); a subscribed
// calendar is no account's, so its copy is never among them.
const ownByUID = "o.event IN (SELECT id FROM event WHERE account = ? AND uid = ?)"

// Series is the event as its calendar object holds it, with the owner's edits; false when none
// is held or it cannot be read.
func (s *Store) Series(ctx context.Context, id model.EventID) (model.EventSeries, bool, error) {
	var text sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT series_json FROM event WHERE id = ?`, int64(id)).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return model.EventSeries{}, false, nil
	}
	if err != nil {
		return model.EventSeries{}, false, wrap("series", err)
	}
	series, ok := decodeSeries(text)
	return series, ok, nil
}

// ownAddressesColumn is the account's extra sender addresses as stored in its data (a JSON array,
// NULL for none), read with its email (ownOf).
const ownAddressesColumn = "json_extract(a.data, '$.addresses')"

// ownOf is every address of an account, its own first, from its email and ownAddressesColumn;
// none for no account.
func ownOf(email, extra sql.NullString) []string {
	if !email.Valid || email.String == "" {
		return nil
	}
	own := []string{strings.ToLower(email.String)}
	var list []model.SenderAddress
	if extra.Valid && json.Unmarshal([]byte(extra.String), &list) == nil {
		for _, s := range list {
			own = append(own, strings.ToLower(s.Email))
		}
	}
	return own
}

// recomputeHidden works out again whether each of the account's events is an invitation the
// owner declined, after the account's addresses changed.
func recomputeHidden(ctx context.Context, tx execer, id model.AccountID) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, series_json FROM event WHERE account = ?`, string(id))
	if err != nil {
		return err
	}
	type held struct {
		id     int64
		series sql.NullString
	}
	var all []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.id, &h.series); err != nil {
			_ = rows.Close()
			return err
		}
		all = append(all, h)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, h := range all {
		if series, ok := decodeSeries(h.series); ok {
			if err := saveSeries(ctx, tx, series, h.id); err != nil {
				return err
			}
		}
	}
	return nil
}
