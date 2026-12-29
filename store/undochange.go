// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// Undone is what undoing a message change given up did here.
type Undone struct {
	// Folder is where the message is now and UID its number there; From is the folder it left,
	// 0 when it did not move.
	Folder model.FolderID
	UID    uint32
	From   model.FolderID
	// Changed: its read, flag or junk mark was set back where it is. Dropped: its row went from
	// From, as it could not be put back at its number, and Folder is synced again in full to
	// bring it back. Resync: its row was gone already (deleted for good here), and Folder is
	// synced again in full to bring it back.
	Changed, Dropped, Resync bool
	// Requeued is the folder the later changes queued for the message went from (the move's
	// destination), queued now from RequeuedTo at RequeuedUID; 0 when none was.
	Requeued, RequeuedTo model.FolderID
	RequeuedUID          uint32
}

// UndoChange takes a message change the server would not take out of the queue and undoes it
// here, in one transaction. A read or flag mark is set back unless a later change of the same mark
// is queued, and its folder reconciles its flags in full next time; a phishing mark a report made
// goes. A move (a delete to Trash among them) puts the message back where it was, at its number,
// unless a later move took it on; either way the later changes queued for it from where it went
// are queued from where it is back. A delete for good has the folder it was in synced again in
// full: the message, still on the server, comes back. ErrNoSuchAction when the change is no longer
// queued.
func (s *Store) UndoChange(ctx context.Context, p PendingAction) (Undone, error) {
	var u Undone
	err := s.write(ctx, "undo change", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, p.ID)
		if err := changed(res, err, ErrNoSuchAction); err != nil {
			return err
		}
		a := p.Action
		id := int64(a.Message)
		var folder, uid int64
		err = tx.QueryRowContext(ctx, `SELECT folder, uid FROM message WHERE id = ?`, id).Scan(&folder, &uid)
		held := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch a.Kind {
		case model.ActionSetRead, model.ActionSetFlagged:
			if !held {
				return nil
			}
			u.Folder, u.UID = model.FolderID(folder), uint32Of(uid)
			later, err := queuedLater(ctx, tx, p, string(a.Kind))
			if err != nil || later {
				return err
			}
			column := "is_read"
			if a.Kind == model.ActionSetFlagged {
				column = "is_flagged"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET `+column+` = ? WHERE id = ?`, !a.On, id); err != nil {
				return err
			}
			u.Changed = true
			_, err = tx.ExecContext(ctx, `UPDATE folder SET highest_modseq = NULL WHERE id = ?`, folder)
			return err
		case model.ActionMove, model.ActionMoveTo, model.ActionDelete:
			if !held {
				u.Folder, u.Resync = p.SourceFolder, true
				return resyncFolder(ctx, tx, p.SourceFolder)
			}
			if a.Report == model.ReportPhishing {
				if _, err := tx.ExecContext(ctx, `UPDATE message SET is_phishing = 0 WHERE id = ?`, id); err != nil {
					return err
				}
				u.Changed = true
			}
			return undoMove(ctx, tx, p, model.FolderID(folder), uint32Of(uid), &u)
		}
		return nil
	})
	return u, err
}

// undoMove puts the message of the move p back where it was, when it waits unnumbered where the
// move took it (dest) and no later move took it on, and has the later changes queued for it from
// dest queued from where it is back.
func undoMove(ctx context.Context, tx execer, p PendingAction, at model.FolderID, uid uint32, u *Undone) error {
	u.Folder, u.UID = at, uid
	dest, ok, err := moveDestination(ctx, tx, p)
	if err != nil || !ok || dest == p.SourceFolder {
		return err
	}
	movedOn, err := queuedLater(ctx, tx, p, string(model.ActionMove), string(model.ActionMoveTo), string(model.ActionDelete))
	if err != nil {
		return err
	}
	back, backUID := p.SourceFolder, p.SourceUID
	if at == dest && uid == 0 && !movedOn {
		putBack, err := mayPutBack(ctx, tx, p)
		if err != nil {
			return err
		}
		if putBack {
			if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ?, uid = ? WHERE id = ?`,
				int64(back), int64(backUID), int64(p.Action.Message)); err != nil {
				return err
			}
			u.Folder, u.UID, u.From = back, backUID, dest
		} else {
			// No number to put it back at: the row goes, and the folder it was in brings it back.
			if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id = ?`, int64(p.Action.Message)); err != nil {
				return err
			}
			u.Folder, u.UID, u.From, u.Dropped = back, 0, dest, true
			backUID = 0
			if err := resyncFolder(ctx, tx, back); err != nil {
				return err
			}
		}
	}
	u.Requeued, u.RequeuedTo, u.RequeuedUID = dest, back, backUID
	_, err = tx.ExecContext(ctx, `UPDATE pending_action SET source_folder = ?, source_uid = ?
		WHERE account = ? AND id > ? AND json_extract(action, '$.message') = ? AND source_folder = ?`,
		int64(back), int64(backUID), string(p.Account), p.ID, int64(p.Action.Message), int64(dest))
	return err
}

// moveDestination is the folder the move p takes its message to; false when it has none here.
func moveDestination(ctx context.Context, tx execer, p PendingAction) (model.FolderID, bool, error) {
	a := p.Action
	var dest int64
	var err error
	switch a.Kind {
	case model.ActionMoveTo:
		err = tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE id = ? AND account = ?`, int64(a.ToFolder), string(p.Account)).Scan(&dest)
	case model.ActionMove:
		dest, err = folderOfKind(ctx, tx, string(p.Account), a.ToKind)
	case model.ActionDelete:
		dest, err = folderOfKind(ctx, tx, string(p.Account), model.FolderTrash)
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSuchFolder) {
		return 0, false, nil
	}
	return model.FolderID(dest), err == nil, err
}

// mayPutBack is whether the message of the move p can go back at its number: its folder still
// held, the number known and no other message holding it.
func mayPutBack(ctx context.Context, tx execer, p PendingAction) (bool, error) {
	if p.SourceUID == 0 {
		return false, nil
	}
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM folder WHERE id = ? AND account = ?)
		AND NOT EXISTS (SELECT 1 FROM message WHERE folder = ? AND uid = ?)`,
		int64(p.SourceFolder), string(p.Account), int64(p.SourceFolder), int64(p.SourceUID)).Scan(&ok)
	return ok, err
}

// queuedLater is whether a change of one of the kinds to p's message is queued after p.
func queuedLater(ctx context.Context, tx execer, p PendingAction, kinds ...string) (bool, error) {
	var later bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pending_action WHERE account = ? AND id > ?
		AND json_extract(action, '$.message') = ? AND json_extract(action, '$.kind') IN (SELECT value FROM json_each(?)))`,
		string(p.Account), p.ID, int64(p.Action.Message), jsonOf(kinds)).Scan(&later)
	return later, err
}

// resyncFolder has the folder synced again in full: its mod-sequence, its Graph delta link and
// its JMAP state are forgotten, so the next sync asks for all of its window.
func resyncFolder(ctx context.Context, tx execer, folder model.FolderID) error {
	for _, q := range []string{
		`UPDATE folder SET highest_modseq = NULL WHERE id = ?`,
		`UPDATE graph_folder SET link = NULL WHERE folder = ?`,
		`UPDATE jmap_folder SET state = '' WHERE folder = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, int64(folder)); err != nil {
			return err
		}
	}
	return nil
}
