// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// JMAPFolder is the folder's Mailbox id and the Email state its mail was last brought in step
// at ("" for none); false when the folder has no Mailbox id.
func (s *Store) JMAPFolder(ctx context.Context, folder model.FolderID) (jmapID, state string, ok bool, err error) {
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT jmap_id, state FROM jmap_folder WHERE folder = ?`, int64(folder)).
		Scan(&jmapID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, wrap("jmap folder", err)
	}
	return jmapID, state, true, nil
}

// SetJMAPFolder keeps the folder's Mailbox id; a folder that had another starts over (its state
// forgotten). Another folder of the account held under the same id lets go of it.
// ErrNoSuchFolder when the folder is gone.
func (s *Store) SetJMAPFolder(ctx context.Context, folder model.FolderID, jmapID string) error {
	return s.write(ctx, "set jmap folder", func(tx execer) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchFolder
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_folder WHERE account = ? AND jmap_id = ? AND folder != ?`,
			account, jmapID, int64(folder)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO jmap_folder (folder, account, jmap_id) VALUES (?, ?, ?)
			ON CONFLICT (folder) DO UPDATE SET jmap_id = excluded.jmap_id,
				state = CASE WHEN jmap_folder.jmap_id = excluded.jmap_id THEN jmap_folder.state ELSE '' END`,
			int64(folder), account, jmapID)
		return err
	})
}

// SetJMAPState keeps the Email state the folder's mail is now in step at.
func (s *Store) SetJMAPState(ctx context.Context, folder model.FolderID, state string) error {
	_, err := s.exec(ctx, `UPDATE jmap_folder SET state = ? WHERE folder = ?`, state, int64(folder))
	return wrap("set jmap state", err)
}

// NextJMAPUID gives the next uid of a JMAP folder's messages: from 1 upward, past every uid the
// folder holds, and never the same twice. ErrNoSuchFolder for a folder with no Mailbox id.
func (s *Store) NextJMAPUID(ctx context.Context, folder model.FolderID) (uint32, error) {
	return s.NextJMAPUIDs(ctx, folder, 1)
}

// NextJMAPUIDs is NextJMAPUID of n messages at once (a sync's page): the first of n uids in a row.
func (s *Store) NextJMAPUIDs(ctx context.Context, folder model.FolderID, n int) (uint32, error) {
	return s.nextUIDs(ctx, "next jmap uid", jmapNumbering, folder, n)
}

// JMAPMessages is the messages the folder holds under these Email ids, by Email id, in one read; an
// id not held is left out.
func (s *Store) JMAPMessages(ctx context.Context, folder model.FolderID, jmapIDs []string) (map[string]model.MessageID, error) {
	return heldByKey(ctx, s.readDB(ctx), "jmap messages", `SELECT jmap_id, message FROM jmap_message WHERE folder = ?
		AND jmap_id IN (SELECT value FROM json_each(?))`, int64(folder), jmapIDs)
}

// JMAPMessage is the message the folder holds under the Email id; false when none.
func (s *Store) JMAPMessage(ctx context.Context, folder model.FolderID, jmapID string) (model.MessageID, bool, error) {
	var id int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT message FROM jmap_message WHERE folder = ? AND jmap_id = ?`,
		int64(folder), jmapID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, wrap("jmap message", err)
	}
	return model.MessageID(id), true, nil
}

// JMAPHeldPage is a page of the messages the folder holds under an Email id, by that id: the limit
// lowest Email ids past after ("" from the first).
func (s *Store) JMAPHeldPage(ctx context.Context, folder model.FolderID, after string, limit int) (map[string]model.MessageID, error) {
	out := map[string]model.MessageID{}
	if limit <= 0 {
		return out, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT jmap_id, message FROM jmap_message WHERE folder = ? AND jmap_id > ?
		ORDER BY jmap_id LIMIT ?`, int64(folder), after, limit)
	if err != nil {
		return nil, wrap("jmap held", err)
	}
	defer rows.Close()
	for rows.Next() {
		var jmapID string
		var id int64
		if err := rows.Scan(&jmapID, &id); err != nil {
			return nil, wrap("jmap held", err)
		}
		out[jmapID] = model.MessageID(id)
	}
	return out, wrap("jmap held", rows.Err())
}

// JMAPIDOf is the message's Email id and the blob of its raw form; false when it has none.
func (s *Store) JMAPIDOf(ctx context.Context, message model.MessageID) (jmapID, blobID string, ok bool, err error) {
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT jmap_id, blob_id FROM jmap_message WHERE message = ?`, int64(message)).
		Scan(&jmapID, &blobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, wrap("jmap id of", err)
	}
	return jmapID, blobID, true, nil
}

// SetJMAPMessage keeps the message's Email id and blob in the folder it is in now (a move takes
// its mapping along); an empty blob keeps the one held. Another message the folder held under
// the same Email id lets go of it. ErrNoSuchMessage when the message is gone.
func (s *Store) SetJMAPMessage(ctx context.Context, message model.MessageID, folder model.FolderID, jmapID, blobID string) error {
	return s.write(ctx, "set jmap message", func(tx execer) error {
		return setJMAPMessage(ctx, tx, message, folder, jmapID, blobID)
	})
}

func setJMAPMessage(ctx context.Context, tx execer, message model.MessageID, folder model.FolderID, jmapID, blobID string) error {
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE id = ?)`, int64(message)).
		Scan(&held); err != nil {
		return err
	}
	if !held {
		return ErrNoSuchMessage
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_message WHERE folder = ? AND jmap_id = ? AND message != ?`,
		int64(folder), jmapID, int64(message)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO jmap_message (message, folder, jmap_id, blob_id) VALUES (?, ?, ?, ?)
		ON CONFLICT (message) DO UPDATE SET folder = excluded.folder, jmap_id = excluded.jmap_id,
			blob_id = CASE WHEN excluded.blob_id = '' THEN jmap_message.blob_id ELSE excluded.blob_id END`,
		int64(message), int64(folder), jmapID, blobID)
	return err
}

// JMAPRow is a row read from JMAP with its Email id and blob.
type JMAPRow struct {
	Row            model.MessageRow
	JMAPID, BlobID string
}

// UpsertJMAPMessages is UpsertMessages of rows read from JMAP, each kept with its Email id and
// blob in the same transaction: a row is never held without them.
func (s *Store) UpsertJMAPMessages(ctx context.Context, folder model.FolderID, rows []JMAPRow) ([]model.MessageID, error) {
	return s.upsertInGroups(ctx, "upsert jmap messages", folder, len(rows),
		func(tx execer, account string, i int, joins *threadJoins) (int64, error) {
			j := rows[i]
			r := j.Row
			r.Account, r.Folder = model.AccountID(account), folder
			id, err := upsertRow(ctx, tx, r, joins)
			if err != nil {
				return 0, err
			}
			return id, setJMAPMessage(ctx, tx, model.MessageID(id), folder, j.JMAPID, j.BlobID)
		})
}

// MoveCandidate is a message held from another protocol that the new one's mail has not been
// matched to yet: in the folder being matched, or queued to change from it (a move made here not
// yet sent).
type MoveCandidate struct {
	ID     model.MessageID
	Folder model.FolderID
	// UID is its number in its folder as the other protocol gave it, 0 for none.
	UID uint32
	// EmailID is the server's id of the mail across folders as the other protocol gave it ("oid:"
	// RFC 8474's EMAILID over IMAP, the Email id over JMAP), MessageIDHeader its Message-ID; either
	// "" for none.
	EmailID, MessageIDHeader string
	Date                     time.Time
	// Size is its size as the server gave it, 0 when not known.
	Size int
	// OnServer: for a row waiting in another folder for a change queued from this one, the change
	// was queued with the message's place on the server (its uid, or its Email id), so the message
	// was there; false for one that exists only here (a draft never saved to the server).
	OnServer bool
}

// maxCandidates bounds the candidates read for one folder's match.
const maxCandidates = 10_000

// MoveCandidates is the messages of the folder's match not matched to an Email yet, newest first,
// at most limit (maxCandidates at most): those the folder holds numbered by the server, and those a
// change queued from the folder names that are elsewhere now (a move made here not yet sent).
func (s *Store) MoveCandidates(ctx context.Context, folder model.FolderID, limit int) ([]MoveCandidate, error) {
	return s.candidates(ctx, folder, limit, `NOT EXISTS (SELECT 1 FROM jmap_message j WHERE j.message = m.id) AND`)
}

// MoveCandidatesByEmailID is MoveCandidates of the folder's match whose id across folders is one
// of ids, as the other protocol gave it (bare, or "oid:" and it), at most len(ids) of them: a
// message that matches by that id matches whatever round it is in.
func (s *Store) MoveCandidatesByEmailID(ctx context.Context, folder model.FolderID, ids []string) ([]MoveCandidate, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	forms := make([]string, 0, 2*len(ids))
	for _, id := range ids {
		forms = append(forms, id, "oid:"+id)
	}
	return s.candidates(ctx, folder, min(len(ids), maxCandidates), `NOT EXISTS (SELECT 1 FROM jmap_message j WHERE j.message = m.id) AND
		m.email_id IN (SELECT value FROM json_each(?3)) AND`, jsonOf(forms))
}

// HeldCandidates is MoveCandidates whatever they are matched to: every message of the folder's
// match, for a move back from JMAP.
func (s *Store) HeldCandidates(ctx context.Context, folder model.FolderID, limit int) ([]MoveCandidate, error) {
	return s.candidates(ctx, folder, limit, "")
}

// HeldCandidatesAfter is HeldCandidates past after in their order (older, or as old with a lower
// id): the next page.
func (s *Store) HeldCandidatesAfter(ctx context.Context, folder model.FolderID, limit int, after MoveCandidate) ([]MoveCandidate, error) {
	return s.candidates(ctx, folder, limit, `(m.date < ?3 OR (m.date = ?3 AND m.id < ?4)) AND`,
		after.Date.UnixNano(), int64(after.ID))
}

// MaxCandidates is the most candidates one read gives.
const MaxCandidates = maxCandidates

func (s *Store) candidates(ctx context.Context, folder model.FolderID, limit int, where string, more ...any) ([]MoveCandidate, error) {
	limit = min(max(limit, 0), maxCandidates)
	args := append([]any{int64(folder), limit}, more...)
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, m.folder, m.uid, m.email_id, COALESCE(m.message_id_header, ''), m.date,
		m.size, EXISTS (SELECT 1 FROM pending_action q WHERE q.source_folder = ?1 AND json_extract(q.action, '$.message') = m.id
			AND (q.source_uid > 0 OR COALESCE(q.source_graph, '') != '')) FROM message m WHERE `+where+` ((m.folder = ?1 AND m.uid > 0) OR (m.folder != ?1 AND m.id IN
			(SELECT json_extract(p.action, '$.message') FROM pending_action p WHERE p.source_folder = ?1)))
		ORDER BY m.date DESC, m.id DESC LIMIT ?2`, args...)
	if err != nil {
		return nil, wrap("move candidates", err)
	}
	defer rows.Close()
	var out []MoveCandidate
	for rows.Next() {
		var c MoveCandidate
		var id, in, uid, date int64
		if err := rows.Scan(&id, &in, &uid, &c.EmailID, &c.MessageIDHeader, &date, &c.Size, &c.OnServer); err != nil {
			return nil, wrap("move candidates", err)
		}
		c.ID, c.Folder, c.Date = model.MessageID(id), model.FolderID(in), time.Unix(0, date).UTC()
		if uid > 0 && uid <= math.MaxUint32 {
			c.UID = uint32(uid)
		}
		out = append(out, c)
	}
	return out, wrap("move candidates", rows.Err())
}

// JMAPFolders is the account's folders that still have a Mailbox id: over IMAP, those whose
// messages are still numbered as JMAP numbered them (RenumberFolder).
func (s *Store) JMAPFolders(ctx context.Context, account model.AccountID) ([]model.FolderID, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT folder FROM jmap_folder WHERE account = ? ORDER BY folder LIMIT ?`,
		string(account), maxFolders)
	if err != nil {
		return nil, wrap("jmap folders", err)
	}
	defer rows.Close()
	var out []model.FolderID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, wrap("jmap folders", err)
		}
		out = append(out, model.FolderID(id))
	}
	return out, wrap("jmap folders", rows.Err())
}

// Renumbered is a message's place as IMAP gives it: its uid, and its id across folders as IMAP
// gives it ("oid:" EMAILID, "" for none).
type Renumbered struct {
	UID     uint32
	EmailID string
}

// RenumberFolder numbers a folder's messages as IMAP numbers them: each message in uids that the
// folder holds takes its uid and email id there, and a change queued from the folder for a message
// in uids its uid as the change's; every other message the folder holds numbered goes (the server
// no longer has it), and every other change queued from it has its uid forgotten. The folder
// takes uidValidity with no sync state, and lets go of its Mailbox id and its messages' Email ids.
//
// The messages are written in groups: the folder's sync state forgotten first, then what goes,
// then what stays unnumbered, then numbered anew, and the folder's numbering last, so a stop
// between groups leaves rows a sync finds again by their Message-ID, and the folder numbered as
// before, to be dropped and synced anew.
func (s *Store) RenumberFolder(ctx context.Context, folder model.FolderID, uidValidity uint32, uids map[model.MessageID]Renumbered) error {
	err := s.write(ctx, "renumber folder", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE folder SET highest_modseq = NULL WHERE id = ?`, int64(folder))
		if err := changed(res, err, ErrNoSuchFolder); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE pending_action SET source_uid = 0 WHERE source_folder = ?`, int64(folder))
		return err
	})
	if err != nil {
		return err
	}
	numbered, err := s.allIDs(ctx, "renumber folder", `SELECT id FROM message WHERE folder = ? AND uid > 0`, int64(folder))
	if err != nil {
		return err
	}
	var gone []model.MessageID
	for _, id := range numbered {
		if _, kept := uids[id]; !kept {
			gone = append(gone, id)
		}
	}
	kept := make([]model.MessageID, 0, len(uids))
	for id := range uids {
		kept = append(kept, id)
	}
	slices.Sort(kept)
	err = s.inGroups(ctx, "renumber folder", len(gone), func(tx execer, from, to int) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id IN (SELECT value FROM json_each(?)) AND folder = ? AND uid > 0`,
			jsonOf(gone[from:to]), int64(folder))
		return err
	})
	if err != nil {
		return err
	}
	// Unnumbered all before any is numbered anew: a uid given may be one another row holds yet.
	err = s.inGroups(ctx, "renumber folder", len(kept), func(tx execer, from, to int) error {
		_, err := tx.ExecContext(ctx, `UPDATE message SET uid = 0 WHERE id IN (SELECT value FROM json_each(?)) AND folder = ?`,
			jsonOf(kept[from:to]), int64(folder))
		return err
	})
	if err != nil {
		return err
	}
	err = s.inGroups(ctx, "renumber folder", len(kept), func(tx execer, from, to int) error {
		for _, id := range kept[from:to] {
			to := uids[id]
			if _, err := tx.ExecContext(ctx, `UPDATE message SET uid = ?, email_id = ? WHERE id = ? AND folder = ?`,
				int64(to.UID), to.EmailID, int64(id), int64(folder)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET source_uid = ? WHERE source_folder = ?
				AND json_extract(action, '$.message') = ?`, int64(to.UID), int64(folder), int64(id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.write(ctx, "renumber folder", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE folder SET uid_validity = ?, highest_modseq = NULL WHERE id = ?`,
			int64(uidValidity), int64(folder))
		if err := changed(res, err, ErrNoSuchFolder); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_message WHERE folder = ?`, int64(folder)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM jmap_folder WHERE folder = ?`, int64(folder))
		return err
	})
}

// MatchJMAPMessage keeps that a message held from another protocol is the Email of jmapID in the
// folder's Mailbox (the folder it is in on the server: the one a queued move takes it from, until
// the move is sent), its id across folders now the Email's. The row stays as it is: its id, body,
// when it was opened and all else, but for a size it was held without, which is the Email's (size,
// 0 when not known). ErrNoSuchMessage when it is gone.
func (s *Store) MatchJMAPMessage(ctx context.Context, message model.MessageID, folder model.FolderID, jmapID, blobID string,
	size int) error {
	return s.write(ctx, "match jmap message", func(tx execer) error {
		if err := setJMAPMessage(ctx, tx, message, folder, jmapID, blobID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE message SET email_id = ?, size = CASE WHEN size = 0 AND ? > 0 THEN ? ELSE size END
			WHERE id = ?`, jmapID, size, size, int64(message))
		return err
	})
}

// ForgetJMAPMail lets go of everything JMAP numbered of the account's mail (its Mailbox ids, Email
// states, Email ids): the account's mail comes over another protocol now, and should it come over
// JMAP again, it is matched again from the start. The rows stay.
func (s *Store) ForgetJMAPMail(ctx context.Context, account model.AccountID) error {
	return s.write(ctx, "forget jmap mail", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM jmap_message WHERE folder IN (SELECT id FROM folder WHERE account = ?)`,
			string(account)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM jmap_folder WHERE account = ?`, string(account))
		return err
	})
}
