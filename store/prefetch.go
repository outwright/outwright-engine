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

// DatedAhead is how far after now a message may be dated and still be fetched ahead (a server's
// clock a little ahead); one dated later is fetched when it is opened.
const DatedAhead = 24 * time.Hour

// BodiesToFetch is up to limit of the account's messages on the server held without a body, dated
// since or later and no later than DatedAhead after now, outside the folders leftOut, not found too
// large under a cap of capMB or more, and not marked unfit to fetch ahead at now, in the order their
// bodies are fetched ahead: the Inbox's first, then Sent's, then every other folder's but Junk
// (hostile), Trash and Drafts (held here); in each, newest first, read or not. Only folders
// kept up to date (SyncMode) are fetched ahead. A mail held in Junk or Trash too is fetched by its
// copy elsewhere, and one whose copy in another folder holds its body is not fetched again.
func (s *Store) BodiesToFetch(ctx context.Context, account model.AccountID, since, now time.Time, capMB int,
	leftOut []model.FolderID, limit int) ([]model.MessageID, error) {
	if leftOut == nil {
		leftOut = []model.FolderID{}
	}
	candidate, args := aheadCandidateSQL(since, now, capMB)
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM message m INDEXED BY message_without_body
		JOIN folder f ON f.id = m.folder
		WHERE m.account = ? AND m.body IS NULL AND `+candidate+` AND m.folder NOT IN (SELECT value FROM json_each(?))
		ORDER BY f.is_view, CASE f.kind WHEN ? THEN 0 WHEN ? THEN 1 ELSE 2 END, m.date DESC, m.id DESC LIMIT ?`,
		append(append([]any{string(account)}, args...), jsonOf(leftOut),
			string(model.FolderInbox), string(model.FolderSent), clampLimit(limit, maxRows))...)
	return out, wrap("bodies to fetch", err)
}

// aheadCandidateSQL is, in SQL on message m of folder f, whether its body is to be fetched ahead
// (held without one or not): on the server, dated since or later and no later than DatedAhead
// after now, not found too large under a cap of capMB or more, not marked unfit at now, not let go
// of, in a folder kept up to date (SyncMode) but Junk (hostile), Trash and Drafts (held here), and
// no copy of its mail elsewhere holding the body. Its values follow it in args.
func aheadCandidateSQL(since, now time.Time, capMB int) (string, []any) {
	return `m.uid > 0 AND m.date >= ? AND m.date <= ? AND m.too_large_mb < ? AND m.unfit_until <= ? AND m.dropped = 0
		AND f.kind NOT IN (?, ?, ?) AND ` + defaultModeSQL + ` = 'kept'
		AND NOT EXISTS (SELECT 1 FROM message t WHERE m.email_id != '' AND t.email_id != '' AND t.account = m.account
			AND t.email_id = m.email_id AND t.id != m.id AND t.body IS NOT NULL)`,
		[]any{since.UnixNano(), now.Add(DatedAhead).UnixNano(), capMB, now.UnixNano(),
			string(model.FolderJunk), string(model.FolderTrash), string(model.FolderDrafts)}
}

// CountBodiesToFetchIn is how many bodies BodiesToFetchIn would give without its limit: what is
// left to fetch ahead of the folder.
func (s *Store) CountBodiesToFetchIn(ctx context.Context, folder model.FolderID, since, now time.Time, capMB int) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM message m INDEXED BY message_without_body_folder
		JOIN folder f ON f.id = m.folder
		WHERE m.folder = ? AND m.body IS NULL AND m.uid > 0 AND m.date >= ? AND m.date <= ? AND m.too_large_mb < ?
		AND m.unfit_until <= ? AND m.dropped = 0 AND f.kind != ?
		AND NOT EXISTS (SELECT 1 FROM message t WHERE m.email_id != '' AND t.email_id != '' AND t.account = m.account
			AND t.email_id = m.email_id AND t.id != m.id AND t.body IS NOT NULL)`,
		int64(folder), since.UnixNano(), now.Add(DatedAhead).UnixNano(), capMB, now.UnixNano(),
		string(model.FolderJunk)).Scan(&n)
	return n, wrap("count bodies to fetch in", err)
}

// BodiesToFetchIn is BodiesToFetch of one folder, whatever its sync mode (the folder on screen),
// in the order its list shows them: newest first. Junk is never fetched ahead.
func (s *Store) BodiesToFetchIn(ctx context.Context, folder model.FolderID, since, now time.Time, capMB int,
	limit int) ([]model.MessageID, error) {
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM message m INDEXED BY message_without_body_folder
		JOIN folder f ON f.id = m.folder
		WHERE m.folder = ? AND m.body IS NULL AND m.uid > 0 AND m.date >= ? AND m.date <= ? AND m.too_large_mb < ?
		AND m.unfit_until <= ? AND m.dropped = 0 AND f.kind != ?
		AND NOT EXISTS (SELECT 1 FROM message t WHERE m.email_id != '' AND t.email_id != '' AND t.account = m.account
			AND t.email_id = m.email_id AND t.id != m.id AND t.body IS NOT NULL)
		ORDER BY m.date DESC, m.id DESC LIMIT ?`,
		int64(folder), since.UnixNano(), now.Add(DatedAhead).UnixNano(), capMB, now.UnixNano(),
		string(model.FolderJunk), clampLimit(limit, maxRows))
	return out, wrap("bodies to fetch in", err)
}

// MarkTooLarge keeps that the message's body is over a cap of mb: it is not fetched ahead under
// that cap or a smaller one, across restarts, and is again under a larger one.
func (s *Store) MarkTooLarge(ctx context.Context, message model.MessageID, mb int) error {
	_, err := s.exec(ctx, `UPDATE message SET too_large_mb = MAX(too_large_mb, ?) WHERE id = ?`, mb, int64(message))
	return wrap("mark too large", err)
}

// MarkUnfitAhead keeps that the message is not to be fetched ahead until until: what its server
// gave of it did not hold together (its bytes another length than its size, or changing between
// reads). It is fetched when it is opened, and a change of how mail is fetched ahead (a setting)
// lets it be tried again.
func (s *Store) MarkUnfitAhead(ctx context.Context, message model.MessageID, until time.Time) error {
	_, err := s.exec(ctx, `UPDATE message SET unfit_until = ? WHERE id = ?`, until.UnixNano(), int64(message))
	return wrap("mark unfit ahead", err)
}

// MarkOpened keeps that the owner read the messages at: their bodies are spared when room is made.
// One write for them all.
func (s *Store) MarkOpened(ctx context.Context, messages []model.MessageID, at time.Time) error {
	if len(messages) == 0 {
		return nil
	}
	return s.write(ctx, "mark opened", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `UPDATE message SET opened_at = ? WHERE id IN (SELECT value FROM json_each(?))`,
			at.UnixNano(), jsonOf(messages))
		return err
	})
}

// DropRule is what DropOldestBody may let go of: a body of the Accounts, none of Except (what a
// pass kept), dated before Before, or more than DatedAhead after Now (a date that far ahead is not
// to be trusted; one within it counts as now); not opened at Spared or since, unless SparedFull
// (the bodies opened since come to the total alone: SparedBytes), when the one opened longest ago
// goes too.
type DropRule struct {
	Before, Now time.Time
	Accounts    []model.AccountID
	Except      []model.MessageID
	Spared      time.Time
	SparedFull  bool
}

func (r DropRule) args() []any {
	except := r.Except
	if except == nil {
		except = []model.MessageID{}
	}
	return []any{jsonOf(r.Accounts), r.Before.UnixNano(), r.Spared.UnixNano(), string(model.FolderDrafts),
		r.Now.Add(DatedAhead).UnixNano(), jsonOf(except)}
}

// droppable is the bodies a DropRule may let go of (?1 its accounts, ?2 before, ?3 spared, ?4
// Drafts, ?5 the latest date trusted, ?6 except): held, of a message its server numbers, outside
// Drafts, not refused for sending, and with no change waiting for the server, by the message's
// place or by its id (WaitsForServer's rule; the unary plus lets SQLite search
// pending_action_message). Each of droppableAhead, droppableOlder and droppableSpared adds a range
// of message_with_body and the order the bodies go in.
const droppable = `FROM message m INDEXED BY message_with_body JOIN folder f ON f.id = m.folder
	WHERE m.body IS NOT NULL AND m.uid > 0 AND m.id NOT IN (SELECT value FROM json_each(?6))
	AND m.account IN (SELECT value FROM json_each(?1)) AND f.kind != ?4 AND COALESCE(m.not_sent, '') = ''
	AND NOT EXISTS (SELECT 1 FROM pending_action p WHERE p.source_folder = m.folder AND p.source_uid = m.uid)
	AND NOT EXISTS (SELECT 1 FROM pending_action p WHERE json_extract(p.action, '$.message') = +m.id)`

const (
	droppableAhead  = ` AND m.opened_at < ?3 AND m.date > ?5 ORDER BY m.date ASC, m.id ASC`
	droppableOlder  = ` AND m.opened_at < ?3 AND m.date < ?2 ORDER BY m.date ASC, m.id ASC`
	droppableSpared = ` AND m.opened_at >= ?3 AND m.date < ?2 ORDER BY m.opened_at ASC, m.id ASC`
)

// SparedBytes is what the bodies opened at spared or since come to (a range of
// message_with_body, as only those may be dropped).
func (s *Store) SparedBytes(ctx context.Context, spared time.Time) (int64, error) {
	var n int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(`+bodyBytesOf("message")+`), 0) FROM message INDEXED BY message_with_body
		WHERE body IS NOT NULL AND uid > 0 AND opened_at >= ?`, spared.UnixNano()).Scan(&n)
	return n, wrap("spared bytes", err)
}

// CanDrop is whether DropOldestBody has a body to let go of under r.
func (s *Store) CanDrop(ctx context.Context, r DropRule) (bool, error) {
	var can bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 `+droppable+droppableAhead+`) OR EXISTS (SELECT 1 `+droppable+droppableOlder+`)`,
		r.args()...).Scan(&can)
	if err != nil || can || !r.SparedFull {
		return can, wrap("can drop", err)
	}
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 `+droppable+droppableSpared+`)`, r.args()...).Scan(&can)
	return can, wrap("can drop", err)
}

// Dropped is a body DropOldestBody let go of: its bytes, and whether it was one spared for being
// opened (SparedFull).
type Dropped struct {
	Bytes  int64
	Spared bool
}

// DropOldestBody lets go of a body held to make room, as r allows: one dated too far ahead first,
// else the oldest, else (spared ones coming to the total) the one opened longest ago. Only the body
// goes (the row, its flags and preview stay, and the server keeps the mail), and it is fetched
// again when the message is opened, never ahead (it is marked dropped). False when there is none
// to drop.
func (s *Store) DropOldestBody(ctx context.Context, r DropRule) (Dropped, bool, error) {
	var d Dropped
	dropped := false
	err := s.write(ctx, "drop oldest body", func(tx execer) error {
		var id int64
		args := r.args()
		err := tx.QueryRowContext(ctx, `SELECT m.id, `+bodyBytesOf("m")+` `+droppable+droppableAhead+` LIMIT 1`, args...).Scan(&id, &d.Bytes)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT m.id, `+bodyBytesOf("m")+` `+droppable+droppableOlder+` LIMIT 1`, args...).Scan(&id, &d.Bytes)
		}
		if errors.Is(err, sql.ErrNoRows) && r.SparedFull {
			d.Spared = true
			err = tx.QueryRowContext(ctx, `SELECT m.id, `+bodyBytesOf("m")+` `+droppable+droppableSpared+` LIMIT 1`, args...).Scan(&id, &d.Bytes)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		dropped = true
		if _, err := tx.ExecContext(ctx, `UPDATE message SET dropped = 1 WHERE id = ?`, id); err != nil {
			return err
		}
		return putBody(ctx, tx, id, nil)
	})
	if err != nil || !dropped {
		return Dropped{}, false, wrap("drop oldest body", err)
	}
	return d, true, nil
}

// BodyBytes is what every account's bodies held come to, in bytes: kept in body_total by every
// write of a body (bodyTotalMigration), so reading it reads one row.
func (s *Store) BodyBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT bytes FROM body_total`).Scan(&n)
	return n, wrap("body bytes", err)
}

// bodyTotalMigration keeps what the bodies held come to in body_total, summed once here and then
// moved by triggers on every row written, its body taken or let go of, or removed (a removed
// account's messages too): a body's bytes as bodyBytesOf reads them, nothing for a row without
// one. It is a migration: once released it never changes.
func bodyTotalMigration() string {
	held := func(m string) string {
		return `(CASE WHEN ` + m + `.body IS NULL THEN 0 ELSE ` + bodyBytesOf(m) + ` END)`
	}
	return `CREATE TABLE body_total (id INTEGER PRIMARY KEY CHECK (id = 0), bytes INTEGER NOT NULL);
	INSERT INTO body_total (id, bytes) SELECT 0, COALESCE(SUM(` + held("message") + `), 0) FROM message;
	CREATE TRIGGER body_total_added AFTER INSERT ON message WHEN NEW.body IS NOT NULL BEGIN
		UPDATE body_total SET bytes = bytes + ` + held("NEW") + `;
	END;
	CREATE TRIGGER body_total_removed AFTER DELETE ON message WHEN OLD.body IS NOT NULL BEGIN
		UPDATE body_total SET bytes = bytes - ` + held("OLD") + `;
	END;
	CREATE TRIGGER body_total_changed AFTER UPDATE OF body, body_bytes ON message
		WHEN ` + held("NEW") + ` != ` + held("OLD") + ` BEGIN
		UPDATE body_total SET bytes = bytes + ` + held("NEW") + ` - ` + held("OLD") + `;
	END`
}

// BodyTwins are the other rows of the message's mail held without a body: the same mail in
// another folder (the same email_id, as Gmail's labels and All Mail show one mail), whose body is
// the message's own.
func (s *Store) BodyTwins(ctx context.Context, message model.MessageID) ([]model.MessageID, error) {
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT t.id FROM message m JOIN message t
		ON t.account = m.account AND t.email_id = m.email_id AND t.id != m.id
		WHERE m.id = ? AND m.email_id != '' AND t.email_id != '' AND t.body IS NULL ORDER BY t.id LIMIT ?`, int64(message), maxTwins)
	return out, wrap("body twins", err)
}

// maxTwins is the most rows of one mail BodyTwins gives.
const maxTwins = 100
