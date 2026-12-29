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

// PushRetry is what push renewal keeps of an account it could not make push for again: how many
// passing failures came in a row (Failures), how many of them were a server that did not prove
// itself (NotSetUp), when the next try is due (Next), the code of a lasting refusal ("" for none),
// and when mail that came without a push last had the account checked (EvidenceAt).
type PushRetry struct {
	Account    model.AccountID
	Failures   int
	NotSetUp   int
	Next       time.Time
	Refused    string
	EvidenceAt time.Time
}

// PushRetry is the account's retry record; ok is false when it has none.
func (s *Store) PushRetry(ctx context.Context, account model.AccountID) (PushRetry, bool, error) {
	r := PushRetry{Account: account}
	var next, evidence int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT failures, not_set_up, next_at, refused, evidence_at FROM push_retry WHERE account = ?`,
		string(account)).Scan(&r.Failures, &r.NotSetUp, &next, &r.Refused, &evidence)
	if errors.Is(err, sql.ErrNoRows) {
		return PushRetry{}, false, nil
	}
	if err != nil {
		return PushRetry{}, false, wrap("push retry", err)
	}
	r.Next, r.EvidenceAt = timeOf(next), timeOf(evidence)
	return r, true, nil
}

// timeOf is the time of nanoseconds kept, the zero time for 0.
func timeOf(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

// nanosOf is t as kept, 0 for the zero time.
func nanosOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// SetPushRetry keeps r, in place of the account's record; a record already kept keeps its
// EvidenceAt, which only ClaimPushEvidence moves.
func (s *Store) SetPushRetry(ctx context.Context, r PushRetry) error {
	_, err := s.exec(ctx, `INSERT INTO push_retry (account, failures, not_set_up, next_at, refused, evidence_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (account) DO UPDATE SET failures = excluded.failures, not_set_up = excluded.not_set_up,
		next_at = excluded.next_at, refused = excluded.refused`,
		string(r.Account), r.Failures, r.NotSetUp, nanosOf(r.Next), r.Refused, nanosOf(r.EvidenceAt))
	return wrap("set push retry", err)
}

// ForgetPushRetry forgets the account's record.
func (s *Store) ForgetPushRetry(ctx context.Context, account model.AccountID) error {
	_, err := s.exec(ctx, `DELETE FROM push_retry WHERE account = ?`, string(account))
	return wrap("forget push retry", err)
}

// ClaimPushEvidence is whether mail without a push may have the account checked now: none in the
// last every (or the last one dated after now), and if so records now, in one write; previous is
// the check before it (zero for none).
func (s *Store) ClaimPushEvidence(ctx context.Context, account model.AccountID, now time.Time, every time.Duration) (claimed bool, previous time.Time, err error) {
	err = s.write(ctx, "claim push evidence", func(tx execer) error {
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT evidence_at FROM push_retry WHERE account = ?`, string(account)).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		previous = timeOf(last)
		if !previous.IsZero() && !previous.After(now) && now.Sub(previous) < every {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO push_retry (account, failures, not_set_up, next_at, refused, evidence_at)
			VALUES (?, 0, 0, 0, '', ?) ON CONFLICT (account) DO UPDATE SET evidence_at = excluded.evidence_at`,
			string(account), now.UnixNano()); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed, previous, err
}

// NextPushRetry is the earliest time an account waiting after a passing failure may be tried
// again (not one refused for good); zero for none.
func (s *Store) NextPushRetry(ctx context.Context) (time.Time, error) {
	var next sql.NullInt64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT MIN(next_at) FROM push_retry WHERE refused = '' AND failures > 0`).Scan(&next)
	if err != nil {
		return time.Time{}, wrap("next push retry", err)
	}
	if !next.Valid {
		return time.Time{}, nil
	}
	return timeOf(next.Int64), nil
}
