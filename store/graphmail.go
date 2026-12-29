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

// ErrUIDsSpent is a Graph folder whose engine uids are all given: no message more is numbered.
var ErrUIDsSpent = errors.New("store: the folder's uids are spent")

// GraphFolder is the folder's Graph id and its delta link ("" when none is kept); false when the
// folder has no Graph id.
func (s *Store) GraphFolder(ctx context.Context, folder model.FolderID) (graphID, link string, ok bool, err error) {
	var kept sql.NullString
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT graph_id, link FROM graph_folder WHERE folder = ?`, int64(folder)).
		Scan(&graphID, &kept)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, wrap("graph folder", err)
	}
	return graphID, kept.String, true, nil
}

// SetGraphFolder keeps the folder's Graph id and its delta link ("" for none). Another folder of
// the account held under the same Graph id lets go of it. ErrNoSuchFolder when the folder is gone.
func (s *Store) SetGraphFolder(ctx context.Context, folder model.FolderID, graphID, link string) error {
	return s.write(ctx, "set graph folder", func(tx execer) error { return setGraphFolder(ctx, tx, folder, graphID, link) })
}

func setGraphFolder(ctx context.Context, tx execer, folder model.FolderID, graphID, link string) error {
	var account string
	err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchFolder
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_folder WHERE account = ? AND graph_id = ? AND folder != ?`,
		account, graphID, int64(folder)); err != nil {
		return err
	}
	var kept any
	if link != "" {
		kept = link
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO graph_folder (folder, account, graph_id, link) VALUES (?, ?, ?, ?)
		ON CONFLICT (folder) DO UPDATE SET graph_id = excluded.graph_id, link = excluded.link`,
		int64(folder), account, graphID, kept)
	return err
}

// GraphDeltaDays is the sync window, in days, the folder's delta began with: 0 for one begun
// before the window was kept (the default's), or no delta.
func (s *Store) GraphDeltaDays(ctx context.Context, folder model.FolderID) (int, error) {
	var days int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT delta_days FROM graph_folder WHERE folder = ?`, int64(folder)).Scan(&days)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return days, wrap("graph delta days", err)
}

// SetGraphDelta is SetGraphFolder of a delta begun now, under a window of days, kept with its link
// in one write. ErrNoSuchFolder when the folder is gone.
func (s *Store) SetGraphDelta(ctx context.Context, folder model.FolderID, graphID, link string, days int) error {
	return s.write(ctx, "set graph delta", func(tx execer) error {
		if err := setGraphFolder(ctx, tx, folder, graphID, link); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE graph_folder SET delta_days = ? WHERE folder = ?`, days, int64(folder))
		return err
	})
}

// NextGraphUID gives the next uid of a Graph folder's messages: from 1 upward, past every uid the
// folder holds, and never the same twice. ErrNoSuchFolder for a folder with no Graph id.
func (s *Store) NextGraphUID(ctx context.Context, folder model.FolderID) (uint32, error) {
	return s.NextGraphUIDs(ctx, folder, 1)
}

// NextGraphUIDs is NextGraphUID of n messages at once (a sync's page): the first of n uids in a row.
func (s *Store) NextGraphUIDs(ctx context.Context, folder model.FolderID, n int) (uint32, error) {
	return s.nextUIDs(ctx, "next graph uid", graphNumbering, folder, n)
}

// GraphMessages is the messages the folder holds under these Graph ids, by Graph id, in one read;
// an id not held is left out.
func (s *Store) GraphMessages(ctx context.Context, folder model.FolderID, graphIDs []string) (map[string]model.MessageID, error) {
	return heldByKey(ctx, s.readDB(ctx), "graph messages", `SELECT graph_id, message FROM graph_message WHERE folder = ?
		AND graph_id IN (SELECT value FROM json_each(?))`, int64(folder), graphIDs)
}

// GraphIDsOf is the Graph id of each of the messages that has one, in one read.
func (s *Store) GraphIDsOf(ctx context.Context, messages []model.MessageID) (map[model.MessageID]string, error) {
	out := make(map[model.MessageID]string, len(messages))
	if len(messages) == 0 {
		return out, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT message, graph_id FROM graph_message
		WHERE message IN (SELECT value FROM json_each(?))`, jsonOf(messages))
	if err != nil {
		return nil, wrap("graph ids of", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var gid string
		if err := rows.Scan(&id, &gid); err != nil {
			return nil, wrap("graph ids of", err)
		}
		out[model.MessageID(id)] = gid
	}
	return out, wrap("graph ids of", rows.Err())
}

// GraphMessage is the message the folder holds under the Graph id; false when none.
func (s *Store) GraphMessage(ctx context.Context, folder model.FolderID, graphID string) (model.MessageID, bool, error) {
	var id int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT message FROM graph_message WHERE folder = ? AND graph_id = ?`,
		int64(folder), graphID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, wrap("graph message", err)
	}
	return model.MessageID(id), true, nil
}

// GraphHeld is a message the store holds under a Graph id.
type GraphHeld struct {
	Message model.MessageID
	GraphID string
}

// GraphTwins is at most limit of the folder's messages held from Graph whose Message-ID another
// of them has too, each with its Graph id: what may be one message held under two ids.
func (s *Store) GraphTwins(ctx context.Context, folder model.FolderID, limit int) ([]GraphHeld, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `
		SELECT g.message, g.graph_id FROM graph_message g JOIN message m ON m.id = g.message
		WHERE g.folder = ? AND m.message_id_header <> '' AND m.message_id_header IN (
			SELECT m2.message_id_header FROM graph_message g2 JOIN message m2 ON m2.id = g2.message
			WHERE g2.folder = ? AND m2.message_id_header <> ''
			GROUP BY m2.message_id_header HAVING COUNT(*) > 1)
		ORDER BY g.message LIMIT ?`, int64(folder), int64(folder), max(limit, 0))
	if err != nil {
		return nil, wrap("graph twins", err)
	}
	defer func() { _ = rows.Close() }()
	var out []GraphHeld
	for rows.Next() {
		var id int64
		var g GraphHeld
		if err := rows.Scan(&id, &g.GraphID); err != nil {
			return nil, wrap("graph twins", err)
		}
		g.Message = model.MessageID(id)
		out = append(out, g)
	}
	return out, wrap("graph twins", rows.Err())
}

// GraphIDOf is the message's Graph id; false when it has none.
func (s *Store) GraphIDOf(ctx context.Context, message model.MessageID) (string, bool, error) {
	var id string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT graph_id FROM graph_message WHERE message = ?`, int64(message)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("graph id of", err)
	}
	return id, true, nil
}

// SetGraphMessage keeps the message's Graph id and conversation, in the folder it is in now (a
// move takes its mapping along); an empty conversation keeps the one held. Another message the
// folder held under the same Graph id lets go of it.
func (s *Store) SetGraphMessage(ctx context.Context, message model.MessageID, folder model.FolderID, graphID, conversation string) error {
	return s.write(ctx, "set graph message", func(tx execer) error {
		return setGraphMessage(ctx, tx, message, folder, graphID, conversation)
	})
}

func setGraphMessage(ctx context.Context, tx execer, message model.MessageID, folder model.FolderID, graphID, conversation string) error {
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE id = ?)`, int64(message)).
		Scan(&held); err != nil {
		return err
	}
	if !held {
		return ErrNoSuchMessage
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM graph_message WHERE folder = ? AND graph_id = ? AND message != ?`,
		int64(folder), graphID, int64(message)); err != nil {
		return err
	}
	var conv any
	if conversation != "" {
		conv = conversation
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO graph_message (message, folder, graph_id, conversation) VALUES (?, ?, ?, ?)
		ON CONFLICT (message) DO UPDATE SET folder = excluded.folder, graph_id = excluded.graph_id,
			conversation = COALESCE(excluded.conversation, graph_message.conversation)`,
		int64(message), int64(folder), graphID, conv)
	return err
}

// GraphRow is a row read from Graph with the message's Graph id and conversation.
type GraphRow struct {
	Row          model.MessageRow
	GraphID      string
	Conversation string
}

// UpsertGraphMessages is UpsertMessages of rows read from Graph, each kept with its Graph id and
// conversation (SetGraphMessage) in the same transaction: a row is never held without them.
func (s *Store) UpsertGraphMessages(ctx context.Context, folder model.FolderID, rows []GraphRow) ([]model.MessageID, error) {
	return s.upsertInGroups(ctx, "upsert graph messages", folder, len(rows),
		func(tx execer, account string, i int, joins *threadJoins) (int64, error) {
			g := rows[i]
			r := g.Row
			r.Account, r.Folder = model.AccountID(account), folder
			id, err := upsertRow(ctx, tx, r, joins)
			if err != nil {
				return 0, err
			}
			return id, setGraphMessage(ctx, tx, model.MessageID(id), folder, g.GraphID, g.Conversation)
		})
}

// ThreadOfConversation is the thread of a message of the account held in the Graph conversation;
// false when none is held.
func (s *Store) ThreadOfConversation(ctx context.Context, account model.AccountID, conversation string) (model.ThreadID, bool, error) {
	if conversation == "" {
		return "", false, nil
	}
	var thread string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT m.thread FROM graph_message g JOIN message m ON m.id = g.message
		WHERE g.conversation = ? AND m.account = ? ORDER BY m.date ASC, m.id ASC LIMIT 1`,
		conversation, string(account)).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("thread of conversation", err)
	}
	return model.ThreadID(thread), true, nil
}

// HeldPlace is where a walk through a folder's held messages stands: the date and id of the last
// one given. The zero place is the start, before the newest.
type HeldPlace struct {
	Date time.Time
	ID   model.MessageID
}

// HeldOutsideWindow is up to limit of the folder's Graph messages dated before since, the newest
// first, from after the place given: those a sync of the window does not see. The place it returns
// is the last one given, the zero place when none is.
func (s *Store) HeldOutsideWindow(ctx context.Context, folder model.FolderID, since time.Time, after HeldPlace, limit int) ([]model.MessageID, HeldPlace, error) {
	start := after == HeldPlace{}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, m.date FROM message m JOIN graph_message g ON g.message = m.id
		WHERE m.folder = ? AND m.uid > 0 AND m.date < ? AND (? OR m.date < ? OR (m.date = ? AND m.id < ?))
		ORDER BY m.date DESC, m.id DESC LIMIT ?`,
		int64(folder), since.UnixNano(), start, after.Date.UnixNano(), after.Date.UnixNano(), int64(after.ID),
		clampLimit(limit, maxRows))
	if err != nil {
		return nil, HeldPlace{}, wrap("held outside window", err)
	}
	defer rows.Close()
	var out []model.MessageID
	var last HeldPlace
	for rows.Next() {
		var id, date int64
		if err := rows.Scan(&id, &date); err != nil {
			return nil, HeldPlace{}, wrap("held outside window", err)
		}
		out = append(out, model.MessageID(id))
		last = HeldPlace{Date: time.Unix(0, date), ID: model.MessageID(id)}
	}
	return out, last, wrap("held outside window", rows.Err())
}

// DropQueuedChanges takes the account's changes to what the server holds out of the queue: what
// they were made on is synced again from the server (an account whose mail moved to Graph). What
// is held only here until it goes stays queued: sends, drafts to save and folders to make.
func (s *Store) DropQueuedChanges(ctx context.Context, account model.AccountID) error {
	_, err := s.exec(ctx, `DELETE FROM pending_action WHERE account = ? AND json_extract(action, '$.kind') NOT IN (?, ?, ?)`,
		string(account), string(model.ActionSend), string(model.ActionSaveDraft), string(model.ActionCreateFolder))
	return wrap("drop queued changes", err)
}
