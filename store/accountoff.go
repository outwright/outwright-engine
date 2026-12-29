// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

var (
	// ErrUnsentWork: the account has changes not on its server yet, so it is not turned off.
	ErrUnsentWork = errors.New("store: the account has changes not sent yet")
	// ErrAccountOff: the account is turned off on this device, so nothing is queued for it.
	ErrAccountOff = errors.New("store: the account is turned off on this device")
)

// accountOffRaise is the triggers' word that a change was queued for an account turned off.
const accountOffRaise = "outwright: account turned off"

// offRaised is err as ErrAccountOff when a trigger refused it for an account turned off.
func offRaised(err error) error {
	if err != nil && strings.Contains(err.Error(), accountOffRaise) {
		return ErrAccountOff
	}
	return err
}

// SetAccountOff turns the account off on this device, or on again. Off, it stays held (Accounts
// lists it) but every read that spans the accounts leaves it out (hiddenAccounts). ErrNoSuchAccount
// for an account not held; ErrUnsentWork turning off one with changes not on its server yet.
// Turned on, its notices' mark is forgotten, so nothing is announced until the mark is set again
// once the mail that came while it was off is in (mail.Coordinator.SetAccountOff).
func (s *Store) SetAccountOff(ctx context.Context, id model.AccountID, off bool) error {
	err := s.write(ctx, "account off", func(tx execer) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM account WHERE id = ?`, string(id)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAccount
		}
		if err != nil {
			return err
		}
		if off {
			var unsent int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM pending_action WHERE account = ?)
				+ (SELECT COUNT(*) FROM event WHERE account = ? AND pending_json IS NOT NULL)
				+ (SELECT COUNT(*) FROM contact WHERE account = ? AND pending_change IS NOT NULL)`,
				string(id), string(id), string(id)).Scan(&unsent); err != nil {
				return err
			}
			if unsent > 0 {
				return ErrUnsentWork
			}
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO account_off (account) VALUES (?)`, string(id))
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM account_off WHERE account = ?`, string(id))
		return err
	})
	if err != nil || off {
		return err
	}
	return s.ForgetMark(ctx, id, MarkNotices)
}

// OffAccounts is the accounts turned off on this device.
func (s *Store) OffAccounts(ctx context.Context) (map[model.AccountID]bool, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT account FROM account_off LIMIT ?`, maxAccounts)
	if err != nil {
		return nil, wrap("off accounts", err)
	}
	defer rows.Close()
	out := map[model.AccountID]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, wrap("off accounts", err)
		}
		out[model.AccountID(id)] = true
	}
	return out, wrap("off accounts", rows.Err())
}

// IsAccountOff is whether the account is turned off on this device.
func (s *Store) IsAccountOff(ctx context.Context, id model.AccountID) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM account_off WHERE account = ?`, string(id)).Scan(&n)
	return n > 0, wrap("account off", err)
}
