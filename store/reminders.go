// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// handedKey is calendar_meta's key for the reminders handed to the system's notifications.
const handedKey = "handedReminders"

// maxStamped is the most events or contacts one call stamps.
const maxStamped = maxRows * 10

// HandedReminder is a reminder as it was handed to the system's notifications: when it fires
// (Unix seconds) and what it says.
type HandedReminder struct {
	Fire  int64  `json:"fire"`
	Title string `json:"title"`
	Body  string `json:"body"`
	// Account, Calendar and Event are what a tap on it opens (wire ids).
	Account  string `json:"account,omitempty"`
	Calendar string `json:"calendar,omitempty"`
	Event    string `json:"event,omitempty"`
	// Occurrence is the token of a series' occurrence, as calendar.events gives it.
	Occurrence string `json:"occurrence,omitempty"`
	// Start and End are the occurrence's (Unix seconds), Day an all-day one's day (YYYY-MM-DD)
	// and Place its place: what a phone writes the body from.
	Start int64  `json:"start,omitempty"`
	End   int64  `json:"end,omitempty"`
	Day   string `json:"day,omitempty"`
	Place string `json:"place,omitempty"`
}

// HandedReminders is every reminder handed to the system's notifications and not withdrawn, by
// its id: what a daemon started again compares its plan with.
func (s *Store) HandedReminders(ctx context.Context) (map[string]HandedReminder, error) {
	var text sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT value FROM calendar_meta WHERE key = ?`, handedKey).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !text.Valid) {
		return map[string]HandedReminder{}, nil
	}
	if err != nil {
		return nil, wrap("handed reminders", err)
	}
	out := map[string]HandedReminder{}
	if json.Unmarshal([]byte(text.String), &out) != nil {
		// Unreadable: as if nothing was handed (what is planned now is handed again).
		return map[string]HandedReminder{}, nil
	}
	return out, nil
}

// SetHandedReminders keeps what is handed to the system's notifications now, in place of what was.
func (s *Store) SetHandedReminders(ctx context.Context, handed map[string]HandedReminder) error {
	if handed == nil {
		handed = map[string]HandedReminder{}
	}
	text, err := json.Marshal(handed)
	if err != nil {
		return wrap("set handed reminders", err)
	}
	_, err = s.exec(ctx, `INSERT OR REPLACE INTO calendar_meta (key, value) VALUES (?, ?)`, handedKey, string(text))
	return wrap("set handed reminders", err)
}

// StampMark is where the events' and contacts' changes stand now: EventsChangedSince and
// ContactsChangedSince read what changed after it. Each change a client is told of (anything it
// shows of an event or a contact) moves it on as it is written.
func (s *Store) StampMark(ctx context.Context) (int64, error) {
	var mark int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT value FROM stamp_count`).Scan(&mark)
	return mark, wrap("stamp mark", err)
}

// Changed is what changed of an account's events or contacts since a mark, each in id order.
type Changed[ID ~int64] struct {
	Added, Changed, Removed []ID
	// Calendars is the calendar of each event told (none for contacts).
	Calendars map[ID]model.CalendarID
}

// Any is whether anything changed.
func (c Changed[ID]) Any() bool { return len(c.Added)+len(c.Changed)+len(c.Removed) > 0 }

// EventsChangedSince is what changed of the account's events (account "": the subscribed
// calendars') since mark: made, changed, or removed, as many of each as maxStamped.
func (s *Store) EventsChangedSince(ctx context.Context, account model.AccountID, mark int64) (Changed[model.EventID], error) {
	filter, args := "account = ?", []any{string(account)}
	if account == "" {
		filter, args = "account IS NULL", nil
	}
	return changedSince[model.EventID](ctx, s.readDB(ctx), "event", filter, args, mark)
}

// ContactsChangedSince is EventsChangedSince of the account's contacts.
func (s *Store) ContactsChangedSince(ctx context.Context, account model.AccountID, mark int64) (Changed[model.ContactID], error) {
	return changedSince[model.ContactID](ctx, s.readDB(ctx), "contact", "account = ?", []any{string(account)}, mark)
}

// changedSince reads the rows of table (event or contact) stamped after mark, and those removed
// after it that were there at mark.
func changedSince[ID ~int64](ctx context.Context, db execer, table, filter string, args []any, mark int64) (Changed[ID], error) {
	op := table + " changes"
	calendar := "0"
	if table == "event" {
		calendar = "calendar"
	}
	out := Changed[ID]{Calendars: map[ID]model.CalendarID{}}
	rows, err := db.QueryContext(ctx, `SELECT id, `+calendar+`, born > ? FROM `+table+` WHERE `+filter+` AND stamp > ?
		ORDER BY id LIMIT ?`, append(append([]any{mark}, args...), mark, maxStamped)...)
	if err != nil {
		return Changed[ID]{}, wrap(op, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, cal int64
		var born bool
		if err := rows.Scan(&id, &cal, &born); err != nil {
			return Changed[ID]{}, wrap(op, err)
		}
		if born {
			out.Added = append(out.Added, ID(id))
		} else {
			out.Changed = append(out.Changed, ID(id))
		}
		out.Calendars[ID(id)] = model.CalendarID(cal)
	}
	if err := rows.Err(); err != nil {
		return Changed[ID]{}, wrap(op, err)
	}
	gone, err := db.QueryContext(ctx, `SELECT id, calendar FROM stamp_gone WHERE kind = ? AND `+filter+` AND stamp > ? AND born <= ?
		ORDER BY id LIMIT ?`, append(append([]any{table}, args...), mark, mark, maxStamped)...)
	if err != nil {
		return Changed[ID]{}, wrap(op, err)
	}
	defer gone.Close()
	for gone.Next() {
		var id, cal int64
		if err := gone.Scan(&id, &cal); err != nil {
			return Changed[ID]{}, wrap(op, err)
		}
		out.Removed = append(out.Removed, ID(id))
		out.Calendars[ID(id)] = model.CalendarID(cal)
	}
	return out, wrap(op, gone.Err())
}
