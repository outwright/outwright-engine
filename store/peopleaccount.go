// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// Each account's people: who its own mail was exchanged with, so what is suggested writing from
// an account is never another account's correspondence. person_account counts, per account and
// address, the messages of the account's Sent folders that went to them and of its Inboxes that
// came from them; the name is the person's (person). The triggers keep it as the messages change,
// and the upkeep fills what was held before (store_fill step people_account), as person's.

// fillPeopleAccount is the fill step of the accounts' people.
const fillPeopleAccount = "people_account"

// opPeopleAccount is the write gate's name of a group of the accounts' people's fill.
const opPeopleAccount = "fill account people"

// personAccountCounted is whether the accounts' people count message x: its id past the fill's
// end, or passed by it.
func personAccountCounted(x string) string {
	return `(SELECT cleared AND (` + x + `.id > until OR ` + x + `.id <= at) FROM store_fill WHERE step = '` + fillPeopleAccount + `')`
}

// personAccountAdd counts message x in its account's people.
func personAccountAdd(x string) string {
	return `INSERT INTO person_account (account, address, sent, received)
			SELECT fo.account, p.a, p.t AND fo.kind = 'sent', p.f AND fo.kind = 'inbox'
			FROM (` + personsOf(x) + `) p JOIN folder fo ON fo.id = ` + x + `.folder
			WHERE (p.t AND fo.kind = 'sent') OR (p.f AND fo.kind = 'inbox')
			ON CONFLICT (account, address) DO UPDATE SET sent = sent + excluded.sent, received = received + excluded.received;
`
}

// personAccountRemove counts message x out of its account's people; one left with none goes.
func personAccountRemove(x string) string {
	return `UPDATE person_account SET sent = sent - (p.t AND p.kind = 'sent'), received = received - (p.f AND p.kind = 'inbox')
			FROM (SELECT q.a, q.f, q.t, fo.kind, fo.account FROM (` + personsOf(x) + `) q JOIN folder fo ON fo.id = ` + x + `.folder) AS p
			WHERE person_account.account = p.account AND person_account.address = p.a;
		DELETE FROM person_account WHERE account = (SELECT account FROM folder WHERE id = ` + x + `.folder) AND sent <= 0 AND received <= 0;
`
}

// peopleAccountEnsured is the accounts' people's table, its fill and its triggers.
var peopleAccountEnsured = []string{
	`CREATE TABLE IF NOT EXISTS person_account (
		account  TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		address  TEXT NOT NULL,
		sent     INTEGER NOT NULL,
		received INTEGER NOT NULL,
		PRIMARY KEY (account, address)
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS person_account_rank ON person_account(account, sent + received DESC, address)
		WHERE sent + received > 0`,
	// Every message held when the table comes is counted by the fill.
	`INSERT OR IGNORE INTO store_fill (step, at, until, cleared, done)
		SELECT '` + fillPeopleAccount + `', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message`,
	`CREATE TRIGGER IF NOT EXISTS person_account_added AFTER INSERT ON message WHEN ` + personAccountCounted("NEW") + ` BEGIN
	` + personAccountAdd("NEW") + `END`,
	`CREATE TRIGGER IF NOT EXISTS person_account_removed AFTER DELETE ON message WHEN ` + personAccountCounted("OLD") + ` BEGIN
	` + personAccountRemove("OLD") + `END`,
	`CREATE TRIGGER IF NOT EXISTS person_account_changed AFTER UPDATE OF folder, from_email, to_json, cc_json ON message
	WHEN (OLD.from_email IS NOT NEW.from_email OR OLD.to_json IS NOT NEW.to_json OR OLD.cc_json IS NOT NEW.cc_json
		OR (OLD.folder IS NOT NEW.folder
			AND EXISTS (SELECT 1 FROM folder f WHERE f.id IN (OLD.folder, NEW.folder) AND f.kind IN ('sent', 'inbox'))))
		AND ` + personAccountCounted("OLD") + ` BEGIN
	` + personAccountRemove("OLD") + personAccountAdd("NEW") + `END`,
	`CREATE TRIGGER IF NOT EXISTS person_account_folder_kind AFTER UPDATE OF kind ON folder
	WHEN OLD.kind IS NOT NEW.kind AND (OLD.kind IN ('sent', 'inbox') OR NEW.kind IN ('sent', 'inbox'))
		AND EXISTS (SELECT 1 FROM message WHERE folder = NEW.id) BEGIN
		UPDATE store_fill SET cleared = 0, at = 0, done = 0 WHERE step = '` + fillPeopleAccount + `';
	END`,
}

// peopleAccountStep is one group of the accounts' people's fill: after a start again, a group of
// what was kept cleared; then the next messages counted in. done is whether the fill is.
func (s *Store) peopleAccountStep(ctx context.Context) (bool, error) {
	if err := s.readAhead(ctx, func(context.Context) error { return nil }); err != nil {
		return false, err
	}
	return s.stepGroup(ctx, opPeopleAccount, func(tx execer, n int) (bool, error) {
		r, err := fillRangeOf(ctx, tx, fillPeopleAccount)
		if err != nil || r.done {
			return r.done, err
		}
		if !r.cleared {
			res, err := tx.ExecContext(ctx, `DELETE FROM person_account WHERE (account, address) IN
				(SELECT account, address FROM person_account LIMIT ?)`, n)
			if err != nil {
				return false, err
			}
			if gone, err := res.RowsAffected(); err != nil || gone > 0 {
				return false, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE store_fill SET cleared = 1, at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM message)
				WHERE step = ?`, fillPeopleAccount)
			return false, err
		}
		last, got, err := nextIDs(ctx, tx, r, n)
		if err != nil {
			return false, err
		}
		if got > 0 {
			if _, err := tx.ExecContext(ctx, `WITH x AS (SELECT id, date, folder, from_email, from_name, to_json, cc_json FROM message
				WHERE id > ?1 AND id <= ?2), b AS (`+batchPersons+`)
				INSERT INTO person_account (account, address, sent, received)
				SELECT fo.account, b.a, SUM(b.t AND fo.kind = 'sent'), SUM(b.f AND fo.kind = 'inbox')
				FROM b JOIN folder fo ON fo.id = b.folder WHERE fo.kind IN ('sent', 'inbox') GROUP BY fo.account, b.a
				HAVING SUM(b.t AND fo.kind = 'sent') + SUM(b.f AND fo.kind = 'inbox') > 0
				ON CONFLICT (account, address) DO UPDATE SET sent = sent + excluded.sent, received = received + excluded.received`,
				r.at, last); err != nil {
				return false, err
			}
		}
		if got < n {
			_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = until, done = 1 WHERE step = ?`, fillPeopleAccount)
			return true, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, last, fillPeopleAccount)
		return false, err
	})
}

// PeopleOf are those the account's mail was exchanged with, the most messages (sent and
// received) first, then by address, each with the newest name its mail gives them; at most limit.
// ErrNotFilled until the fill is done.
func (s *Store) PeopleOf(ctx context.Context, account model.AccountID, limit int) ([]Person, error) {
	done, err := fillDone(ctx, s.db, fillPeopleAccount)
	if err != nil {
		return nil, wrap("account people", err)
	}
	if !done {
		return nil, ErrNotFilled
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT pa.address, COALESCE(p.name, ''), pa.sent, pa.received FROM person_account pa
		LEFT JOIN person p ON p.address = pa.address
		WHERE pa.account = ? AND pa.sent + pa.received > 0 ORDER BY pa.sent + pa.received DESC, pa.address LIMIT ?`,
		string(account), clampLimit(limit, maxRows))
	if err != nil {
		return nil, wrap("account people", err)
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.Address.Email, &p.Address.Name, &p.Sent, &p.Received); err != nil {
			return nil, wrap("account people", err)
		}
		out = append(out, p)
	}
	return out, wrap("account people", rows.Err())
}
