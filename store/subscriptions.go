// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// maxSubscriptions is the most subscribed calendars read at once.
const maxSubscriptions = 1_000

// SubscriptionValidators is what the last answer for a subscription gave, to ask with next time
// and to tell an unchanged body by; "" for none.
type SubscriptionValidators struct {
	ETag, LastModified string
	// BodyHash is the lowercase hex SHA-256 of the last body read.
	BodyHash string
}

// AddSubscription adds a read-only calendar for a subscription, of no account, named by the owner.
// Its address is in the secret store under key; only its host is here. color nil is the palette's.
func (s *Store) AddSubscription(ctx context.Context, key, host, name string, color *int) (model.CalendarID, error) {
	return s.AddFeedSubscription(ctx, key, host, name, false, color)
}

// AddFeedSubscription is AddSubscription, fromFeed saying the name is the one the feed gave.
func (s *Store) AddFeedSubscription(ctx context.Context, key, host, name string, fromFeed bool, color *int) (model.CalendarID, error) {
	var id int64
	err := s.write(ctx, "add subscription", func(tx execer) error {
		href := "subscription:" + key
		shade := model.PaletteColor("", href)
		if color != nil {
			shade = *color
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO calendar (account, href, name, color, is_read_only) VALUES (NULL, ?, ?, ?, 1)`,
			href, name, shade&0xFFFFFF)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO calendar_subscription (calendar, key, host, name_from_feed) VALUES (?, ?, ?, ?)`,
			id, key, host, fromFeed)
		return err
	})
	return model.CalendarID(id), err
}

// Subscriptions is the subscribed calendars, by name.
func (s *Store) Subscriptions(ctx context.Context) ([]model.CalendarSubscription, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+calendarColumns+`, s.key, s.host, s.fetched_at, s.failure, s.name_from_feed
		FROM calendar_subscription s JOIN calendar c ON c.id = s.calendar ORDER BY c.name, c.id LIMIT ?`, maxSubscriptions)
	if err != nil {
		return nil, wrap("subscriptions", err)
	}
	defer rows.Close()
	var out []model.CalendarSubscription
	for rows.Next() {
		var sub model.CalendarSubscription
		var account sql.NullString
		var fetched sql.NullInt64
		var failure sql.NullString
		c := &sub.Calendar
		if err := rows.Scan(&c.ID, &account, &c.Href, &c.Name, &c.Color, &c.IsReadOnly, &c.IsDefault, &sub.Key, &sub.Host,
			&fetched, &failure, &sub.NameFromFeed); err != nil {
			return nil, wrap("subscriptions", err)
		}
		c.AccountID = model.AccountID(account.String)
		if fetched.Valid {
			sub.FetchedAt = ptrTo(time.Unix(fetched.Int64, 0).UTC())
		}
		if failure.Valid {
			sub.Failure = knownFailure(failure.String)
		}
		out = append(out, sub)
	}
	return out, wrap("subscriptions", rows.Err())
}

// knownFailure is a stored failure, one it does not know a server failure.
func knownFailure(text string) model.SubscriptionFailure {
	switch f := model.SubscriptionFailure(text); f {
	case model.FailureUnreachable, model.FailureUnshared, model.FailureUnpublished, model.FailureNotCalendar,
		model.FailureTooLarge, model.FailureServer, model.FailureNoAddress:
		return f
	}
	return model.FailureServer
}

// SubscriptionValidators is what the subscription's last answer gave.
func (s *Store) SubscriptionValidators(ctx context.Context, cal model.CalendarID) (SubscriptionValidators, error) {
	var etag, modified, hash sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT etag, last_modified, body_hash FROM calendar_subscription WHERE calendar = ?`, int64(cal)).
		Scan(&etag, &modified, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriptionValidators{}, nil
	}
	return SubscriptionValidators{ETag: etag.String, LastModified: modified.String, BodyHash: hash.String}, wrap("subscription validators", err)
}

// SetSubscriptionFetched: a fetch went through. Its time and validators are kept, any failure
// cleared.
func (s *Store) SetSubscriptionFetched(ctx context.Context, cal model.CalendarID, at time.Time, v SubscriptionValidators) error {
	_, err := s.exec(ctx, `UPDATE calendar_subscription SET fetched_at = ?, failure = NULL, etag = ?, last_modified = ?,
		body_hash = ? WHERE calendar = ?`, at.Unix(), nullable(v.ETag), nullable(v.LastModified), nullable(v.BodyHash), int64(cal))
	return wrap("subscription fetched", err)
}

// SetSubscriptionFailure: a fetch failed. Its time and failure are kept, the validators as they were.
func (s *Store) SetSubscriptionFailure(ctx context.Context, cal model.CalendarID, failure model.SubscriptionFailure, at time.Time) error {
	_, err := s.exec(ctx, `UPDATE calendar_subscription SET fetched_at = ?, failure = ? WHERE calendar = ?`,
		at.Unix(), string(failure), int64(cal))
	return wrap("subscription failure", err)
}

// UpdateSubscription renames and recolours a subscribed calendar; ErrNoSuchCalendar when it is not one.
// A name other than the one it has is the owner's from then on.
func (s *Store) UpdateSubscription(ctx context.Context, cal model.CalendarID, name string, color int) error {
	return s.write(ctx, "update subscription", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE calendar_subscription SET name_from_feed = 0
			WHERE calendar = ? AND (SELECT name FROM calendar WHERE id = ?) IS NOT ?`, int64(cal), int64(cal), name); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE calendar SET name = ?, color = ?
			WHERE id = ? AND id IN (SELECT calendar FROM calendar_subscription)`, name, color&0xFFFFFF, int64(cal))
		return changed(res, err, ErrNoSuchCalendar)
	})
}

// RemoveSubscription removes the subscription with its events and gives the key its address is
// kept under, for the secret store; false when it is not one.
func (s *Store) RemoveSubscription(ctx context.Context, cal model.CalendarID) (string, bool, error) {
	var key string
	found := false
	err := s.write(ctx, "remove subscription", func(tx execer) error {
		err := tx.QueryRowContext(ctx, `SELECT key FROM calendar_subscription WHERE calendar = ?`, int64(cal)).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_, err = tx.ExecContext(ctx, `DELETE FROM calendar WHERE id = ?`, int64(cal))
		return err
	})
	return key, found, err
}
