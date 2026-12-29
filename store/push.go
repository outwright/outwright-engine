// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// maxPushRows is the most push registrations read at once (the relay takes ten a device).
const maxPushRows = 1_000

// PushRegistration is one account with push on: its relay subscription (id and the address the
// mail server pushes to), the method its server side was made with and that method's handle for
// it, and for an addressed method the address its sender posts to ("" for none). No secret: the
// subscription's keys and the device's secret are in the secret store.
type PushRegistration struct {
	Subscription string
	PushURL      string
	Account      model.Account
	Method       string
	Handle       string
	Address      string
	// CoversFolders is whether the server side wakes the phone for the alerting folders too.
	CoversFolders bool
}

// PushIssued is an address handed out for an account and not yet checked: its relay subscription
// is pending until the check passes.
type PushIssued struct {
	Account      model.Account
	Subscription string
	PushURL      string
	Method       string
	Handle       string
	Address      string
}

// PushDevice is the relay device and the APNs token it was last given; its secret is not here.
type PushDevice struct {
	ID    string
	Token []byte
}

// SavePushRegistration keeps r, in place of the one of its subscription.
func (s *Store) SavePushRegistration(ctx context.Context, r PushRegistration) error {
	data, err := json.Marshal(r.Account)
	if err != nil {
		return wrap("save push registration", err)
	}
	_, err = s.exec(ctx, `INSERT INTO push_registration (subscription, account, account_data, push_url, method, handle, address,
		covers_folders) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (subscription) DO UPDATE SET account = excluded.account,
		account_data = excluded.account_data, push_url = excluded.push_url, method = excluded.method,
		handle = excluded.handle, address = excluded.address, covers_folders = excluded.covers_folders`,
		r.Subscription, string(r.Account.ID), string(data), r.PushURL, r.Method, r.Handle, r.Address, r.CoversFolders)
	return wrap("save push registration", err)
}

const registrationColumns = `subscription, account_data, push_url, method, handle, address, covers_folders`

// PushRegistrations is every registration, in no particular order. A row that does not read is
// passed over.
func (s *Store) PushRegistrations(ctx context.Context) ([]PushRegistration, error) {
	return s.registrations(ctx, `SELECT `+registrationColumns+` FROM push_registration ORDER BY subscription LIMIT ?`, maxPushRows)
}

// PushRegistrationsOf is the account's registrations (one, but for a moment while an address
// takes over from another method).
func (s *Store) PushRegistrationsOf(ctx context.Context, account model.AccountID) ([]PushRegistration, error) {
	return s.registrations(ctx, `SELECT `+registrationColumns+` FROM push_registration WHERE account = ?
		ORDER BY subscription LIMIT ?`, string(account), maxPushRows)
}

// PushRegistration is the subscription's registration; ok is false when there is none or it
// does not read.
func (s *Store) PushRegistration(ctx context.Context, subscription string) (PushRegistration, bool, error) {
	out, err := s.registrations(ctx, `SELECT `+registrationColumns+` FROM push_registration WHERE subscription = ? LIMIT ?`,
		subscription, 1)
	if err != nil || len(out) == 0 {
		return PushRegistration{}, false, err
	}
	return out[0], true, nil
}

func (s *Store) registrations(ctx context.Context, query string, args ...any) ([]PushRegistration, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap("push registrations", err)
	}
	defer rows.Close()
	var out []PushRegistration
	for rows.Next() {
		var r PushRegistration
		var data string
		if err := rows.Scan(&r.Subscription, &data, &r.PushURL, &r.Method, &r.Handle, &r.Address, &r.CoversFolders); err != nil {
			continue
		}
		a, ok := decodeAccount(data)
		if !ok || r.Subscription == "" || r.Handle == "" || r.Method == "" {
			continue
		}
		r.Account = a
		out = append(out, r)
	}
	return out, wrap("push registrations", rows.Err())
}

// RemovePushRegistration removes the subscription's registration and its renewal mark.
func (s *Store) RemovePushRegistration(ctx context.Context, subscription string) error {
	return s.write(ctx, "remove push registration", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM push_registration WHERE subscription = ?`, subscription); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM push_renewal WHERE subscription = ?`, subscription)
		return err
	})
}

// UpdatePushAccount gives every registration of the account the account as it is now; the
// subscriptions stay as they were. Nothing for an account without push.
func (s *Store) UpdatePushAccount(ctx context.Context, a model.Account) error {
	data, err := json.Marshal(a)
	if err != nil {
		return wrap("update push account", err)
	}
	return s.write(ctx, "update push account", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE push_registration SET account_data = ? WHERE account = ?`, string(data), string(a.ID)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE push_issued SET account_data = ? WHERE account = ?`, string(data), string(a.ID))
		return err
	})
}

// SavePushIssued keeps the address issued for its account, in place of one issued before.
func (s *Store) SavePushIssued(ctx context.Context, i PushIssued) error {
	data, err := json.Marshal(i.Account)
	if err != nil {
		return wrap("save push address", err)
	}
	_, err = s.exec(ctx, `INSERT INTO push_issued (account, account_data, subscription, push_url, method, handle, address)
		VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (account) DO UPDATE SET account_data = excluded.account_data,
		subscription = excluded.subscription, push_url = excluded.push_url, method = excluded.method,
		handle = excluded.handle, address = excluded.address`,
		string(i.Account.ID), string(data), i.Subscription, i.PushURL, i.Method, i.Handle, i.Address)
	return wrap("save push address", err)
}

// PushIssuedFor is the address issued for the account and not yet checked; ok is false when there
// is none or it does not read.
func (s *Store) PushIssuedFor(ctx context.Context, account model.AccountID) (PushIssued, bool, error) {
	var i PushIssued
	var data string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT account_data, subscription, push_url, method, handle, address
		FROM push_issued WHERE account = ?`, string(account)).Scan(&data, &i.Subscription, &i.PushURL, &i.Method, &i.Handle, &i.Address)
	if errors.Is(err, sql.ErrNoRows) {
		return PushIssued{}, false, nil
	}
	if err != nil {
		return PushIssued{}, false, wrap("push address", err)
	}
	a, ok := decodeAccount(data)
	if !ok || i.Subscription == "" || i.Address == "" || i.Method == "" {
		return PushIssued{}, false, nil
	}
	i.Account = a
	return i, true, nil
}

// RemovePushIssued removes the account's issued address.
func (s *Store) RemovePushIssued(ctx context.Context, account model.AccountID) error {
	_, err := s.exec(ctx, `DELETE FROM push_issued WHERE account = ?`, string(account))
	return wrap("remove push address", err)
}

// PushDropped is whether the account's address was dropped since it was last handed out.
func (s *Store) PushDropped(ctx context.Context, account model.AccountID) (bool, error) {
	var one int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT 1 FROM push_dropped WHERE account = ?`, string(account)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, wrap("push dropped", err)
}

// SetPushDropped notes, or forgets, that the account's address was dropped.
func (s *Store) SetPushDropped(ctx context.Context, account model.AccountID, dropped bool) error {
	query := `DELETE FROM push_dropped WHERE account = ?`
	if dropped {
		query = `INSERT OR IGNORE INTO push_dropped (account) VALUES (?)`
	}
	_, err := s.exec(ctx, query, string(account))
	return wrap("set push dropped", err)
}

// PushDevice is the relay device; ok is false when there is none.
func (s *Store) PushDevice(ctx context.Context) (PushDevice, bool, error) {
	var d PushDevice
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT device_id, token FROM push_device WHERE only = 1`).Scan(&d.ID, &d.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return PushDevice{}, false, nil
	}
	if err != nil {
		return PushDevice{}, false, wrap("push device", err)
	}
	if d.ID == "" {
		return PushDevice{}, false, nil
	}
	return d, true, nil
}

// SetPushDevice keeps the relay device, in place of the one before.
func (s *Store) SetPushDevice(ctx context.Context, d PushDevice) error {
	token := d.Token
	if token == nil {
		token = []byte{}
	}
	_, err := s.exec(ctx, `INSERT INTO push_device (only, device_id, token) VALUES (1, ?, ?)
		ON CONFLICT (only) DO UPDATE SET device_id = excluded.device_id, token = excluded.token`, d.ID, token)
	return wrap("set push device", err)
}

// ForgetPushDevice forgets the relay device.
func (s *Store) ForgetPushDevice(ctx context.Context) error {
	_, err := s.exec(ctx, `DELETE FROM push_device`)
	return wrap("forget push device", err)
}

// StartPushRenewals makes the subscription's renewals claimable from now on; one already known
// stays as it is.
func (s *Store) StartPushRenewals(ctx context.Context, subscription string) error {
	_, err := s.exec(ctx, `INSERT OR IGNORE INTO push_renewal (subscription, renewed_at) VALUES (?, NULL)`, subscription)
	return wrap("start push renewals", err)
}

// ClaimPushRenewal is whether a renewal of the subscription is due (the last one at least every
// away from now, either way: a reading of the clock older than every is stale, and a clock set back
// further than every is renewed again), and if so records now as the latest, in one write: of two
// claims at once, in this process or another, one gets it. False for a subscription not started.
func (s *Store) ClaimPushRenewal(ctx context.Context, subscription string, now time.Time, every time.Duration) (bool, error) {
	claimed := false
	err := s.write(ctx, "claim push renewal", func(tx execer) error {
		var last sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT renewed_at FROM push_renewal WHERE subscription = ?`, subscription).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if last.Valid {
			at := time.Unix(0, last.Int64)
			// A claim ahead of now is a renewal that read the clock earlier and claimed later than
			// another: it holds, as does one within every behind.
			if d := now.Sub(at); d < every && d > -every {
				return nil
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE push_renewal SET renewed_at = ? WHERE subscription = ?`, now.UnixNano(), subscription); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed, err
}

// ReleasePushRenewal gives back the claim ClaimPushRenewal made at at, as a renewal made at as
// (earlier), so the next claim gets the renewal once every has passed since as; a later claim,
// since made, stands.
func (s *Store) ReleasePushRenewal(ctx context.Context, subscription string, at, as time.Time) error {
	_, err := s.exec(ctx, `UPDATE push_renewal SET renewed_at = ? WHERE subscription = ? AND renewed_at = ?`,
		as.UnixNano(), subscription, at.UnixNano())
	return wrap("release push renewal", err)
}
