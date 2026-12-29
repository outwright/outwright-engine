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

// People and copies kept on write: who the owner exchanges mail with, each address's mail, and
// which copy of a mail kept in several folders is the one shown are kept by the database as the
// messages change, so mail.people, a person's mail and a search read a page of an index.
//
// A person is an address (lowercased and trimmed, as SQLite's lower() does it), the newest name
// their mail gives them (and in person_name every name it has given them, kept while the person
// is, so a search by a part of a name finds older mail too), how many messages of a Sent folder went to them (To or Cc), how many of an
// Inbox came from them, and the date of their newest mail anywhere. person_message holds every
// address of every message: the sender (role 1), a recipient (role 2), both (3).
//
// A message's extra_copy is 1 when oneCopy hides it: another row of its account with its
// email_id is kept instead (outside the archive first, else the lowest id).
//
// The triggers keep both from the migration on. What was held before is filled by the upkeep in
// groups of messages by id (store_fill): the people count a message once, by the triggers when its
// id is past the fill's end (until) or the fill has passed it (at), else by the fill when it gets
// there; the copies are recomputed, which the triggers' work never contradicts. A folder whose kind
// changes starts the fill again: the people's from nothing (cleared first, in groups), the copies'
// by a recompute. Until a fill is done, what reads it reads the messages as before.

// The fills of store_fill, by step.
const (
	fillPeople = "people"
	fillCopies = "copies"
)

// ErrNotFilled is a read of what the upkeep has not filled yet: the caller reads the messages.
var ErrNotFilled = errors.New("store: not filled yet")

// personAddresses are message x's addresses (a), names (n) and roles (r, 1 sender, 2 recipient),
// one per address it names, as SELECT columns; x is NEW, OLD or a table's alias.
func personAddresses(x string) string {
	each := func(list string) string {
		return `SELECT lower(trim(json_extract(j.value, '$.email'))), COALESCE(CAST(json_extract(j.value, '$.name') AS TEXT), ''), 2
			FROM json_each(CASE WHEN json_valid(` + x + `.` + list + `) THEN ` + x + `.` + list + ` ELSE '[]' END) j`
	}
	return `SELECT lower(trim(` + x + `.from_email)) AS a, ` + x + `.from_name AS n, 1 AS r
		UNION ALL ` + each("to_json") + `
		UNION ALL ` + each("cc_json")
}

// personsOf is message x's people: each address once, its name (any one the message gives it) and
// whether it sent (f) and received (t) the message.
func personsOf(x string) string {
	return `SELECT a, MAX(n) AS n, MAX(r = 1) AS f, MAX(r = 2) AS t FROM (` + personAddresses(x) + `)
		WHERE a IS NOT NULL AND a != '' GROUP BY a`
}

// personCounted is whether the people count message x: its id past the fill's end, or passed by it.
func personCounted(x string) string {
	return `(SELECT cleared AND (` + x + `.id > until OR ` + x + `.id <= at) FROM store_fill WHERE step = 'people')`
}

// personMerge is the upsert of a person's counts: added to, and the newest name kept.
const personMerge = ` ON CONFLICT (address) DO UPDATE SET sent = sent + excluded.sent, received = received + excluded.received,
		last_date = MAX(COALESCE(last_date, excluded.last_date), excluded.last_date),
		name = CASE WHEN excluded.name != '' AND (name_date IS NULL OR excluded.name_date >= name_date)
			THEN excluded.name ELSE name END,
		name_date = CASE WHEN excluded.name != '' AND (name_date IS NULL OR excluded.name_date >= name_date)
			THEN excluded.name_date ELSE name_date END`

// personAdd counts message x in: its addresses' rows and its people's counts.
func personAdd(x string) string {
	return `INSERT OR IGNORE INTO person_name (address, name)
			SELECT a, n FROM (` + personAddresses(x) + `) WHERE a IS NOT NULL AND a != '' AND n != '';
		INSERT OR IGNORE INTO person_message (address, date, message, role)
			SELECT a, ` + x + `.date, ` + x + `.id, f + 2 * t FROM (` + personsOf(x) + `) WHERE true;
		INSERT INTO person (address, name, name_date, sent, received, last_date)
			SELECT p.a, p.n, CASE WHEN p.n != '' THEN ` + x + `.date END, p.t AND fo.kind = 'sent', p.f AND fo.kind = 'inbox', ` + x + `.date
			FROM (` + personsOf(x) + `) p JOIN folder fo ON fo.id = ` + x + `.folder WHERE true` + personMerge + `;
`
}

// personRemove counts message x out; a person left with no mail goes, and one whose newest mail it
// was has the next newest looked up through the address's rows.
func personRemove(x string) string {
	return `UPDATE person SET sent = sent - (p.t AND p.kind = 'sent'), received = received - (p.f AND p.kind = 'inbox')
			FROM (SELECT q.a, q.f, q.t, fo.kind FROM (` + personsOf(x) + `) q JOIN folder fo ON fo.id = ` + x + `.folder) AS p
			WHERE person.address = p.a;
		DELETE FROM person_message WHERE message = ` + x + `.id AND date = ` + x + `.date
			AND address IN (SELECT a FROM (` + personsOf(x) + `));
		UPDATE person SET last_date = (SELECT MAX(pm.date) FROM person_message pm WHERE pm.address = person.address)
			WHERE address IN (SELECT a FROM (` + personsOf(x) + `)) AND last_date = ` + x + `.date;
		DELETE FROM person WHERE address IN (SELECT a FROM (` + personsOf(x) + `)) AND last_date IS NULL;
		DELETE FROM person_name WHERE address IN (SELECT a FROM (` + personsOf(x) + `))
			AND NOT EXISTS (SELECT 1 FROM person p WHERE p.address = person_name.address);
`
}

// copyBest is the copy kept of the mail account a's email_id e: outside the archive first, then the
// lowest id; through message_email_id.
func copyBest(a, e string) string {
	return `(SELECT o.id FROM message o JOIN folder fo ON fo.id = o.folder WHERE o.account = ` + a + ` AND o.email_id = ` + e + `
		AND o.email_id != '' ORDER BY fo.kind = 'archive', o.id LIMIT 1)`
}

// copyKeep sets extra_copy on the copies of the mail account a's email_id e: every one but the one
// kept.
func copyKeep(a, e string) string {
	return `UPDATE message SET extra_copy = 1 WHERE account = ` + a + ` AND email_id = ` + e + ` AND email_id != ''
			AND extra_copy = 0 AND id != ` + copyBest(a, e) + `;
		UPDATE message SET extra_copy = 0 WHERE id = ` + copyBest(a, e) + ` AND extra_copy != 0;
`
}

// peopleMigration is the schema of the people, the address to message table, the copies and their
// fills, and the triggers that keep them: no data is moved (the upkeep fills it). It is a
// migration: once released it never changes.
func peopleMigration() string {
	return `CREATE TABLE person (
		address   TEXT PRIMARY KEY,
		name      TEXT NOT NULL,
		name_date INTEGER,
		sent      INTEGER NOT NULL,
		received  INTEGER NOT NULL,
		last_date INTEGER
	) WITHOUT ROWID;
	CREATE INDEX person_rank ON person(sent + received DESC, address) WHERE sent + received > 0;
	CREATE TABLE person_message (
		address TEXT NOT NULL,
		date    INTEGER NOT NULL,
		message INTEGER NOT NULL,
		role    INTEGER NOT NULL,
		PRIMARY KEY (address, date, message)
	) WITHOUT ROWID;
	CREATE TABLE person_name (
		address TEXT NOT NULL,
		name    TEXT NOT NULL,
		PRIMARY KEY (address, name)
	) WITHOUT ROWID;
	ALTER TABLE message ADD COLUMN extra_copy INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE store_fill (
		step    TEXT PRIMARY KEY,
		at      INTEGER NOT NULL,
		until   INTEGER NOT NULL,
		cleared INTEGER NOT NULL,
		done    INTEGER NOT NULL
	);
	INSERT INTO store_fill (step, at, until, cleared, done)
		SELECT 'people', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message;
	INSERT INTO store_fill (step, at, until, cleared, done)
		SELECT 'copies', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM message;
	CREATE TRIGGER person_added AFTER INSERT ON message WHEN ` + personCounted("NEW") + ` BEGIN
	` + personAdd("NEW") + `END;
	CREATE TRIGGER person_removed AFTER DELETE ON message WHEN ` + personCounted("OLD") + ` BEGIN
	` + personRemove("OLD") + `END;
	CREATE TRIGGER person_changed AFTER UPDATE OF folder, date, from_email, from_name, to_json, cc_json ON message
	WHEN (OLD.folder IS NOT NEW.folder OR OLD.date IS NOT NEW.date OR OLD.from_email IS NOT NEW.from_email
		OR OLD.from_name IS NOT NEW.from_name OR OLD.to_json IS NOT NEW.to_json OR OLD.cc_json IS NOT NEW.cc_json)
		AND ` + personCounted("OLD") + ` BEGIN
	` + personRemove("OLD") + personAdd("NEW") + `END;
	CREATE TRIGGER person_folder_kind AFTER UPDATE OF kind ON folder
	WHEN OLD.kind IS NOT NEW.kind AND (OLD.kind IN ('sent', 'inbox') OR NEW.kind IN ('sent', 'inbox'))
		AND EXISTS (SELECT 1 FROM message WHERE folder = NEW.id) BEGIN
		UPDATE store_fill SET cleared = 0, at = 0, done = 0 WHERE step = 'people';
	END;
	CREATE TRIGGER copy_added AFTER INSERT ON message WHEN NEW.email_id != '' BEGIN
	` + copyKeep("NEW.account", "NEW.email_id") + `END;
	CREATE TRIGGER copy_removed AFTER DELETE ON message WHEN OLD.email_id != '' BEGIN
	` + copyKeep("OLD.account", "OLD.email_id") + `END;
	CREATE TRIGGER copy_changed AFTER UPDATE OF account, folder, email_id ON message
	WHEN OLD.account IS NOT NEW.account OR OLD.folder IS NOT NEW.folder OR OLD.email_id IS NOT NEW.email_id BEGIN
		UPDATE message SET extra_copy = 0 WHERE id = NEW.id AND NEW.email_id = '' AND extra_copy != 0;
	` + copyKeep("OLD.account", "OLD.email_id") + copyKeep("NEW.account", "NEW.email_id") + `END;
	CREATE TRIGGER copy_folder_kind AFTER UPDATE OF kind ON folder
	WHEN (OLD.kind = 'archive') IS NOT (NEW.kind = 'archive') AND EXISTS (SELECT 1 FROM message WHERE folder = NEW.id) BEGIN
		UPDATE store_fill SET at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM message), done = 0 WHERE step = 'copies';
	END`
}

// peopleMovedMigration has a message moved to another folder, and nothing else of it changed, only
// move its people's Sent and Inbox counts from the old folder's kind to the new one's, and only
// when either folder is a Sent folder or an Inbox: its addresses, its date and its names stay as
// they were, so counting it out and in again (person_changed, which still does every other change)
// was work done for nothing on every delete, archive and move. It is a migration: once released it
// never changes.
func peopleMovedMigration() string {
	same := `OLD.date IS NEW.date AND OLD.from_email IS NEW.from_email AND OLD.from_name IS NEW.from_name
		AND OLD.to_json IS NEW.to_json AND OLD.cc_json IS NEW.cc_json`
	return `DROP TRIGGER person_changed;
	CREATE TRIGGER person_changed AFTER UPDATE OF folder, date, from_email, from_name, to_json, cc_json ON message
	WHEN NOT (` + same + `) AND ` + personCounted("OLD") + ` BEGIN
	` + personRemove("OLD") + personAdd("NEW") + `END;
	CREATE TRIGGER person_moved AFTER UPDATE OF folder ON message
	WHEN OLD.folder IS NOT NEW.folder AND ` + same + ` AND ` + personCounted("OLD") + `
		AND EXISTS (SELECT 1 FROM folder f WHERE f.id IN (OLD.folder, NEW.folder) AND f.kind IN ('sent', 'inbox')) BEGIN
		UPDATE person SET sent = sent - (p.t AND p.was = 'sent') + (p.t AND p.now = 'sent'),
			received = received - (p.f AND p.was = 'inbox') + (p.f AND p.now = 'inbox')
			FROM (SELECT q.a, q.f, q.t, fo.kind AS was, fn.kind AS now FROM (` + personsOf("NEW") + `) q
				JOIN folder fo ON fo.id = OLD.folder JOIN folder fn ON fn.id = NEW.folder) AS p
			WHERE person.address = p.a;
	END`
}

// fillDone is whether the fill step is done.
func fillDone(ctx context.Context, q execer, step string) (bool, error) {
	var done bool
	err := q.QueryRowContext(ctx, `SELECT done FROM store_fill WHERE step = ?`, step).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return done, err
}

// opPeople and opCopies are the write gate's names of a group of the people's and the copies' fill.
const (
	opPeople = "fill people"
	opCopies = "fill copies"
)

// fillRange is a step's progress: the last id it passed, where it ends, and whether it is
// clearing (the people's, started again) or done.
type fillRange struct {
	at, until     int64
	cleared, done bool
}

func fillRangeOf(ctx context.Context, tx execer, step string) (fillRange, error) {
	var r fillRange
	err := tx.QueryRowContext(ctx, `SELECT at, until, cleared, done FROM store_fill WHERE step = ?`, step).
		Scan(&r.at, &r.until, &r.cleared, &r.done)
	return r, err
}

// nextIDs are the ids of the next group of n messages of a fill: past at, up to until.
func nextIDs(ctx context.Context, tx execer, r fillRange, n int) (last int64, got int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0), COUNT(*) FROM (SELECT id FROM message
		WHERE id > ? AND id <= ? ORDER BY id LIMIT ?)`, r.at, r.until, n).Scan(&last, &got)
	return last, got, err
}

// stepGroup runs one group of a fill step in the upkeep's class, n rows at most.
func (s *Store) stepGroup(ctx context.Context, op string, run func(tx execer, n int) (bool, error)) (done bool, err error) {
	sizer := s.sizer(classUpkeep, op)
	n := max(1, sizer.size())
	err = s.writeClassRows(ctx, classUpkeep, op, n, func(tx execer) error {
		return sizer.group(n, func() error {
			var stepErr error
			done, stepErr = run(tx, n)
			return stepErr
		})
	})
	return done, err
}

// copiesStep is one group of the copies' fill: the next messages' extra_copy recomputed. done is
// whether the fill is.
func (s *Store) copiesStep(ctx context.Context) (bool, error) {
	if err := s.readAhead(ctx, s.warmCopies); err != nil {
		return false, err
	}
	return s.stepGroup(ctx, opCopies, func(tx execer, n int) (bool, error) {
		r, err := fillRangeOf(ctx, tx, fillCopies)
		if err != nil || r.done {
			return r.done, err
		}
		last, got, err := nextIDs(ctx, tx, r, n)
		if err != nil {
			return false, err
		}
		if got > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE message AS m SET extra_copy = NOT `+oneCopyCondition+`
				WHERE m.id > ? AND m.id <= ? AND m.email_id != '' AND m.extra_copy IS NOT (NOT `+oneCopyCondition+`)`,
				r.at, last); err != nil {
				return false, err
			}
		}
		if got < n {
			_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = until, done = 1 WHERE step = ?`, fillCopies)
			return true, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, last, fillCopies)
		return false, err
	})
}

// batchPersons is personsOf for each message of x, a table of messages: its id, date and folder,
// and each of its people.
const batchPersons = `SELECT id, date, folder, a, MAX(n) AS n, MAX(r = 1) AS f, MAX(r = 2) AS t FROM (` + batchAddresses + `)
	WHERE a IS NOT NULL AND a != '' GROUP BY id, a`

// batchAddresses is personAddresses for each message of x: its id, date and folder, and each
// address it names with the name given there and the role.
const batchAddresses = `SELECT x.id, x.date, x.folder, lower(trim(x.from_email)) AS a, x.from_name AS n, 1 AS r FROM x
		UNION ALL
		SELECT x.id, x.date, x.folder, lower(trim(json_extract(j.value, '$.email'))),
			COALESCE(CAST(json_extract(j.value, '$.name') AS TEXT), ''), 2
			FROM x, json_each(CASE WHEN json_valid(x.to_json) THEN x.to_json ELSE '[]' END) j
		UNION ALL
		SELECT x.id, x.date, x.folder, lower(trim(json_extract(j.value, '$.email'))),
			COALESCE(CAST(json_extract(j.value, '$.name') AS TEXT), ''), 2
			FROM x, json_each(CASE WHEN json_valid(x.cc_json) THEN x.cc_json ELSE '[]' END) j`

// peopleStep is one group of the people's fill: after a start again, a group of what was kept
// cleared; then the next messages counted in. done is whether the fill is.
func (s *Store) peopleStep(ctx context.Context) (bool, error) {
	if err := s.readAhead(ctx, s.warmPeople); err != nil {
		return false, err
	}
	return s.stepGroup(ctx, opPeople, func(tx execer, n int) (bool, error) {
		r, err := fillRangeOf(ctx, tx, fillPeople)
		if err != nil || r.done {
			return r.done, err
		}
		if !r.cleared {
			return false, clearPeople(ctx, tx, n)
		}
		last, got, err := nextIDs(ctx, tx, r, n)
		if err != nil {
			return false, err
		}
		if got > 0 {
			with := `WITH x AS (SELECT id, date, folder, from_email, from_name, to_json, cc_json FROM message
				WHERE id > ?1 AND id <= ?2), b AS (` + batchPersons + `)`
			if _, err := tx.ExecContext(ctx, `WITH x AS (SELECT id, date, folder, from_email, from_name, to_json, cc_json FROM message
				WHERE id > ?1 AND id <= ?2) INSERT OR IGNORE INTO person_name (address, name)
				SELECT a, n FROM (`+batchAddresses+`) WHERE a IS NOT NULL AND a != '' AND n != ''`, r.at, last); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, with+` INSERT OR IGNORE INTO person_message (address, date, message, role)
				SELECT a, date, id, f + 2 * t FROM b WHERE true`, r.at, last); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, with+`, k AS (SELECT b.*, fo.kind AS kind FROM b JOIN folder fo ON fo.id = b.folder),
				named AS (SELECT a, n, date, ROW_NUMBER() OVER (PARTITION BY a ORDER BY date DESC) AS rn FROM b WHERE n != '')
				INSERT INTO person (address, name, name_date, sent, received, last_date)
				SELECT k.a, COALESCE(named.n, ''), named.date, SUM(k.t AND k.kind = 'sent'), SUM(k.f AND k.kind = 'inbox'), MAX(k.date)
				FROM k LEFT JOIN named ON named.a = k.a AND named.rn = 1 WHERE true GROUP BY k.a`+personMerge,
				r.at, last); err != nil {
				return false, err
			}
		}
		if got < n {
			_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = until, done = 1 WHERE step = ?`, fillPeople)
			return true, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, last, fillPeople)
		return false, err
	})
}

// clearPeople deletes a group of n of the people kept, before they are filled again; the last
// group marks them cleared and the fill's end the newest message then.
func clearPeople(ctx context.Context, tx execer, n int) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM person_message WHERE (address, date, message) IN
		(SELECT address, date, message FROM person_message LIMIT ?)`, n)
	if err != nil {
		return err
	}
	gone, err := res.RowsAffected()
	if err != nil || gone > 0 {
		return err
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM person_name WHERE (address, name) IN (SELECT address, name FROM person_name LIMIT ?)`, n)
	if err != nil {
		return err
	}
	if gone, err = res.RowsAffected(); err != nil || gone > 0 {
		return err
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM person WHERE address IN (SELECT address FROM person LIMIT ?)`, n)
	if err != nil {
		return err
	}
	if gone, err = res.RowsAffected(); err != nil || gone > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE store_fill SET cleared = 1, at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM message)
		WHERE step = ?`, fillPeople)
	return err
}

// Person is one the owner exchanges mail with: their address (lowercased) and newest name, how
// many messages of a Sent folder went to them and how many of an Inbox came from them.
type Person struct {
	Address        model.Address
	Sent, Received int
}

// People are those mail was exchanged with, the most messages (sent and received) first, then by
// address; at most limit. ErrNotFilled until the people's fill is done.
func (s *Store) People(ctx context.Context, limit int) ([]Person, error) {
	done, err := fillDone(ctx, s.readDB(ctx), fillPeople)
	if err != nil {
		return nil, wrap("people", err)
	}
	if !done {
		return nil, ErrNotFilled
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT address, name, sent, received FROM person WHERE sent + received > 0
		ORDER BY sent + received DESC, address LIMIT ?`, clampLimit(limit, maxRows))
	if err != nil {
		return nil, wrap("people", err)
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.Address.Email, &p.Address.Name, &p.Sent, &p.Received); err != nil {
			return nil, wrap("people", err)
		}
		out = append(out, p)
	}
	return out, wrap("people", rows.Err())
}

// personKey is an address as the people key it: trimmed, lowercased as SQLite's lower() does (A
// to Z only).
func personKey(address string) string {
	return asciiFold(strings.TrimSpace(address))
}
