// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// ErrSendPending: the draft is queued to be sent as the owner confirmed it, so it is not written
// again until the send has gone or been refused.
var ErrSendPending = errors.New("store: the draft is queued to be sent")

// Draft is a message written, kept in its account's Drafts with the change queued for it.
type Draft struct {
	// Row is the draft's row, its Folder the account's Drafts; an ID writes that draft again.
	Row model.MessageRow
	// Body is the raw message, with what reading it found.
	Body  []byte
	Facts BodyFacts
	// Protection is what it is asked to be sent with; nil asks for nothing.
	Protection *model.ProtectionRequirement
	// Then is queued for the draft kept: ActionSend or ActionSaveDraft.
	Then model.ActionKind
	// Leaving, when set, is the draft it replaces in another account, deleted there through the
	// queue.
	Leaving model.MessageID
	// HoldUntil holds a send until then, in Unix seconds (model.Action.HoldUntil); 0 for none.
	HoldUntil int64
}

// KeepDraft keeps a draft, its body and protection, and queues its change (and the delete of the
// draft it leaves) in one transaction: no draft is kept without its change, nor half written. A
// draft written again is one no address has had yet. A draft whose send is queued is not written
// again (ErrSendPending).
func (s *Store) KeepDraft(ctx context.Context, d Draft) (model.MessageID, error) {
	id, _, err := s.KeepDraftQueued(ctx, d)
	return id, err
}

// KeepDraftQueued is KeepDraft that also answers the id of the change queued for the draft (0
// when none was).
func (s *Store) KeepDraftQueued(ctx context.Context, d Draft) (model.MessageID, int64, error) {
	if d.Then != model.ActionSend && d.Then != model.ActionSaveDraft {
		return 0, 0, &storeError{op: "keep draft", err: model.ErrInvalidAction}
	}
	var id model.MessageID
	var queued int64
	err := s.write(ctx, "keep draft", func(tx execer) error {
		var account string
		if err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(d.Row.Folder)).Scan(&account); err != nil {
			return ErrNoSuchFolder
		}
		for _, old := range []model.MessageID{d.Row.ID, d.Leaving} {
			if old == 0 {
				continue
			}
			from, err := sourceOf(ctx, tx, old)
			if errors.Is(err, ErrNoSuchMessage) && old == d.Row.ID {
				continue // gone meanwhile: kept as a new draft
			}
			if err != nil {
				return err
			}
			sends, err := queuedSends(ctx, tx, from.account, old)
			if err != nil {
				return err
			}
			if len(sends) > 0 {
				return ErrSendPending
			}
		}
		tx = withDraft(tx, d.Protection != nil && d.Protection.Kind.Encrypts() && !d.Protection.PlainChosen)
		row := d.Row
		row.Account = model.AccountID(account)
		kept, err := upsertRow(ctx, tx, row, nil)
		if err != nil {
			return err
		}
		id = model.MessageID(kept)
		if err := setBody(ctx, tx, id, d.Body, d.Facts); err != nil {
			return err
		}
		if err := setProtection(ctx, tx, id, d.Protection); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message SET submitted_to = NULL WHERE id = ?`, kept); err != nil {
			return err
		}
		action := model.Action{Kind: d.Then, Message: id}
		if d.Then == model.ActionSend && d.HoldUntil > 0 {
			action.HoldUntil = d.HoldUntil
		}
		if queued, err = enqueue(ctx, tx, action); err != nil {
			return err
		}
		if d.Leaving != 0 {
			_, err = enqueue(ctx, tx, model.Delete(d.Leaving))
		}
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return id, queued, nil
}

// queuedSends is the queue's sends of the draft, found by the changes' message
// (pending_action_message), never by reading every change the account queued: named, as the
// statistics of a queue analysed while empty make a scan look cheaper.
func queuedSends(ctx context.Context, tx execer, account string, draft model.MessageID) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, action FROM pending_action INDEXED BY pending_action_message WHERE json_extract(action, '$.kind') = ?
		AND account = ? AND json_extract(action, '$.message') = ?`, string(model.ActionSend), account, int64(draft))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var (
			id   int64
			data string
		)
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		if a, err := model.DecodeAction([]byte(data)); err == nil && a.Kind == model.ActionSend && a.Message == draft {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// queuedDrafts is the account's messages queued to be sent or saved.
func queuedDrafts(ctx context.Context, tx execer, account string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT action FROM pending_action INDEXED BY pending_action_kind WHERE json_extract(action, '$.kind') IN (?, ?)
		AND account = ?`, string(model.ActionSend), string(model.ActionSaveDraft), account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if a, err := model.DecodeAction([]byte(data)); err == nil && (a.Kind == model.ActionSend || a.Kind == model.ActionSaveDraft) {
			out = append(out, int64(a.Message))
		}
	}
	return out, rows.Err()
}
