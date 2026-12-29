// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"slices"

	"github.com/outwright/outwright-engine/model"
)

// ResetAccountTelling drops what is held of the account's mail, calendars and contacts, so that
// the next sync brings all of it in again, as a newly added account's. The account stays, with
// its settings, its folders, calendars and address books and the owner's choices on them
// (favourites, alerts, sync modes, the default calendar, colours), its notification marks, what
// the owner blocked, unsubscribed from or queued apart from the mail, and its push. What the
// server told of itself (whether it offers JMAP, where its folders live, today's fetching ahead)
// is asked again. The owner's queued changes go, but those claimed answers true for (a send under
// way outside the account's turn, nil for none), which stay with their drafts. told hears how far
// the deletion of the account's messages has got, as RemoveAccountTelling's does.
//
// Every piece of sync state is forgotten first, in one write, then the messages, events and
// contacts go in groups: a stop between groups leaves the account in place, to be synced whole.
func (s *Store) ResetAccountTelling(ctx context.Context, id model.AccountID, claimed func(int64) bool, told func(done, total int)) error {
	if _, err := s.Account(ctx, id); err != nil {
		return err
	}
	keepActions, keepMessages, err := s.claimedSends(ctx, id, claimed)
	if err != nil {
		return err
	}
	if err := s.write(ctx, "reset account", func(tx execer) error { return forgetSyncState(ctx, tx, id) }); err != nil {
		return err
	}
	if err := s.deleteHeld(ctx, "reset account", id, keepMessages, told); err != nil {
		return err
	}
	return s.write(ctx, "reset account", func(tx execer) error {
		account := string(id)
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE account = ? AND id NOT IN (SELECT value FROM json_each(?))`,
			account, jsonOf(keepActions)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_setting WHERE account = ? AND key IN (?, ?, ?, ?)`,
			account, SettingJMAPOffered, SettingFolderPrefix, SettingAheadSpent, SettingEventSourcePing); err != nil {
			return err
		}
		for _, table := range []string{"auto_replies", "caldav_scheduling", "folder_refusal", "conversation_recounted"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE account = ?`, account); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM event_skipped WHERE calendar IN (SELECT id FROM calendar WHERE account = ?)`,
			account); err != nil {
			return err
		}
		return renumberedForNotices(ctx, tx, id)
	})
}

// renumberedForNotices has the notification marks of the account's folders the engine numbers
// (over JMAP or Graph) taken as renumbered: their mail fetched again takes new numbers above each
// mark, so each mark starts again at its folder's newest message at the next claim, and mail
// dated well before then is not new. An IMAP folder's mail keeps its server's numbers, and its
// mark stays. No UIDVALIDITY is negative.
func renumberedForNotices(ctx context.Context, tx execer, id model.AccountID) error {
	const engineNumbered = `SELECT folder FROM jmap_folder WHERE account = ?1 UNION SELECT folder FROM graph_folder WHERE account = ?1`
	if _, err := tx.ExecContext(ctx, `UPDATE notice_folder_mark SET uid_validity = -1 WHERE account = ?1 AND folder IN (`+
		engineNumbered+`)`, string(id)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE notice_mark SET uid_validity = -1 WHERE account = ?1 AND EXISTS (
		SELECT 1 FROM folder f WHERE f.account = ?1 AND f.kind = ?2 AND f.id IN (`+engineNumbered+`))`,
		string(id), string(model.FolderInbox))
	return err
}

// claimedSends are the account's queued changes claimed answers true for, and the drafts they
// send or save.
func (s *Store) claimedSends(ctx context.Context, id model.AccountID, claimed func(int64) bool) (actions, drafts []int64, err error) {
	// Never nil: json_each of JSON null is one NULL, which no id is NOT IN.
	actions, drafts = []int64{}, []int64{}
	if claimed == nil {
		return actions, drafts, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, json_extract(action, '$.message') FROM pending_action WHERE account = ? ORDER BY id LIMIT ?`,
		string(id), maxRows)
	if err != nil {
		return nil, nil, wrap("reset account", err)
	}
	defer rows.Close()
	for rows.Next() {
		var action int64
		var message *int64
		if err := rows.Scan(&action, &message); err != nil {
			return nil, nil, wrap("reset account", err)
		}
		if !claimed(action) {
			continue
		}
		actions = append(actions, action)
		if message != nil {
			drafts = append(drafts, *message)
		}
	}
	return actions, drafts, wrap("reset account", rows.Err())
}

// forgetSyncState forgets where the account's sync got to: each folder's mod-sequence and how far
// back it is held, each JMAP folder's Email state and each Graph folder's delta link, and each
// calendar's and address book's sync token and listed window. A folder keeps its UIDVALIDITY, and
// a JMAP or Graph folder its id there, so nothing is numbered anew.
func forgetSyncState(ctx context.Context, tx execer, id model.AccountID) error {
	account := string(id)
	for _, query := range []string{
		`UPDATE folder SET highest_modseq = NULL, held_since = NULL WHERE account = ?`,
		`UPDATE jmap_folder SET state = '' WHERE account = ?`,
		`UPDATE graph_folder SET link = NULL, delta_days = 0 WHERE account = ?`,
		`UPDATE calendar SET sync_token = NULL, window_listed_from = NULL WHERE account = ?`,
		`UPDATE address_book SET sync_token = NULL WHERE account = ?`,
	} {
		if _, err := tx.ExecContext(ctx, query, account); err != nil {
			return err
		}
	}
	return nil
}

// deleteHeld deletes the account's messages (but keep), events and contacts in groups, what hangs
// off each going with it, told (when not nil) how far the messages have got: before the first
// goes, and after every group of them.
func (s *Store) deleteHeld(ctx context.Context, op string, id model.AccountID, keep []int64, told func(done, total int)) error {
	if told == nil {
		told = func(int, int) {}
	}
	if keep == nil {
		// json_each of JSON null is one NULL, which no id is NOT IN.
		keep = []int64{}
	}
	var done, total int
	if err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM message WHERE account = ? AND id NOT IN (SELECT value FROM json_each(?))`,
		string(id), jsonOf(keep)).Scan(&total); err != nil {
		return wrap(op, err)
	}
	told(done, total)
	for _, table := range []string{"message", "event", "contact"} {
		step := func(ids []int64) func(tx execer, from, to int) error {
			return func(tx execer, from, to int) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id IN (SELECT value FROM json_each(?)) AND account = ?`,
					jsonOf(ids[from:to]), string(id))
				return err
			}
		}
		err := s.eachPage(ctx, op, `SELECT id FROM `+table+` WHERE account = ?`, []any{string(id)},
			func(page []int64) error {
				ids := page
				if table == "message" && len(keep) > 0 {
					ids = slices.DeleteFunc(slices.Clone(page), func(id int64) bool { return slices.Contains(keep, id) })
				}
				return s.inGroupsThen(ctx, op, len(ids), step(ids), func(from, to int) {
					if table != "message" {
						return
					}
					// Mail the sync brought in meanwhile goes too: the total grows with it.
					done += to - from
					total = max(total, done)
					told(done, total)
				})
			})
		if err != nil {
			return err
		}
		// Mail that left the account meanwhile (a sync's expunge) was never deleted here: what was
		// deleted is all there was.
		if table == "message" && done != total {
			told(done, done)
		}
	}
	return nil
}
