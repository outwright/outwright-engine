// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	err := s.db.QueryRowContext(ctx, `SELECT value FROM calendar_meta WHERE key = ?`, handedKey).Scan(&text)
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

// EventStamps is a stamp of each of the account's events (account "": the subscribed calendars'),
// one that changes whenever anything a client shows of the event changes: comparing two tells the
// events added, changed and removed between them.
func (s *Store) EventStamps(ctx context.Context, account model.AccountID) (map[model.EventID]string, error) {
	filter, args := "account = ?", []any{string(account)}
	if account == "" {
		filter, args = "account IS NULL", nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, coalesce(etag, ''), series_json, coalesce(pending_json, ''),
		coalesce(conflict_json, ''), change_failed, hidden, coalesce(failed_reply_json, ''), coalesce(server_replied_json, ''),
		revision FROM event WHERE `+filter+` ORDER BY id LIMIT ?`, append(args, maxStamped)...)
	if err != nil {
		return nil, wrap("event stamps", err)
	}
	return stamps[model.EventID](rows, 9, "event stamps")
}

// EventCalendars is the calendar of each of the account's events ("" for the subscribed
// calendars), as many as EventStamps holds.
func (s *Store) EventCalendars(ctx context.Context, account model.AccountID) (map[model.EventID]model.CalendarID, error) {
	filter, args := "account = ?", []any{string(account)}
	if account == "" {
		filter, args = "account IS NULL", nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, calendar FROM event WHERE `+filter+` ORDER BY id LIMIT ?`, append(args, maxStamped)...)
	if err != nil {
		return nil, wrap("event calendars", err)
	}
	defer rows.Close()
	out := map[model.EventID]model.CalendarID{}
	for rows.Next() {
		var id, calendar int64
		if err := rows.Scan(&id, &calendar); err != nil {
			return nil, wrap("event calendars", err)
		}
		out[model.EventID(id)] = model.CalendarID(calendar)
	}
	return out, wrap("event calendars", rows.Err())
}

// ContactStamps is a stamp of each of the account's contacts, as EventStamps.
func (s *Store) ContactStamps(ctx context.Context, account model.AccountID) (map[model.ContactID]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, coalesce(etag, ''), details_json, coalesce(pending_change, ''),
		coalesce(conflict_json, ''), change_failed, photo_failed, coalesce(length(photo), 0), revision
		FROM contact WHERE account = ? LIMIT ?`, string(account), maxStamped)
	if err != nil {
		return nil, wrap("contact stamps", err)
	}
	return stamps[model.ContactID](rows, 8, "contact stamps")
}

// stamps reads rows of an id and n columns as the id's hash of the columns.
func stamps[ID ~int64](rows *sql.Rows, n int, op string) (map[ID]string, error) {
	defer rows.Close()
	out := map[ID]string{}
	values := make([]sql.RawBytes, n)
	targets := make([]any, n+1)
	var id int64
	targets[0] = &id
	for i := range values {
		targets[i+1] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, wrap(op, err)
		}
		h := sha256.New()
		for _, v := range values {
			// Each column with its length first, so no two rows hash alike by where a column ends.
			var size [8]byte
			for i, l := 0, len(v); i < 8; i, l = i+1, l>>8 {
				size[i] = byte(l)
			}
			h.Write(size[:])
			h.Write(v)
		}
		out[ID(id)] = hex.EncodeToString(h.Sum(nil)[:16])
	}
	return out, wrap(op, rows.Err())
}
