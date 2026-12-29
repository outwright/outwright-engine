// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// What search finds (#237). A message on its way in, whose body the sync fetches ahead, is left
// out of the search index until its body is here, and is then indexed whole, once: an entry the
// sync made would have to be deleted when the body came, and a delete from the index (secure, so
// a removed message leaves no word behind) seeks every one of its words' lists, which made writing
// bodies fetched ahead most of a pass's time. A message kept without its body on purpose (older
// than the window, too large, fetching ahead held off) is indexed by what is stored once its wait
// is settled (IndexWaiting), and one holding a body whose words are not indexed (moved out of
// Junk) by its body's words (WaitingWithBodies, IndexBodies). Junk is never searched: none of its
// messages is in the index (indexRow, the trigger message_into_junk, IndexWaiting for a store made
// before), and search leaves its folders out (find.go).

// searchedMigration keeps on each message whether it is in the search index (indexed), every
// message held now being in it; finds the messages not in it of an account (message_waiting); and
// takes a message moved into Junk out of the index, however it was moved. It is a migration: once
// released it never changes.
func searchedMigration() string {
	return `ALTER TABLE message ADD COLUMN indexed INTEGER NOT NULL DEFAULT 0;
	UPDATE message SET indexed = 1 WHERE id IN (SELECT rowid FROM message_fts);
	CREATE INDEX message_waiting ON message(account, id) WHERE indexed = 0;
	CREATE TRIGGER message_into_junk AFTER UPDATE OF folder ON message
		WHEN NEW.indexed = 1 AND NEW.folder IN (SELECT id FROM folder WHERE kind = 'junk') BEGIN
		DELETE FROM message_fts WHERE rowid = NEW.id;
		UPDATE message SET indexed = 0 WHERE id = NEW.id;
	END`
}

// waitingGroup is how many messages IndexWaiting reads at a time.
const waitingGroup = 500

// WaitingRule is which messages waiting to be searchable a pass of fetching ahead settles: those
// it would not fetch by store.BodiesToFetch's rule (Since, Now and CapMB as the pass has them),
// those the server would not give it (Refused, and every one in the folders LeftOut), or every one
// (All: fetching ahead held off).
type WaitingRule struct {
	Since, Now time.Time
	CapMB      int
	All        bool
	Refused    []model.MessageID
	LeftOut    []model.FolderID
}

// IndexWaiting settles the waits of the account's messages not in the search index: Junk's entries
// (a store made before Junk was left out, a folder that became Junk) are taken out; every message
// without its body r settles is indexed by what is stored. A message holding its body is left to
// IndexBodies.
func (s *Store) IndexWaiting(ctx context.Context, account model.AccountID, r WaitingRule) error {
	for {
		junk, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM folder f JOIN message m ON m.folder = f.id
			WHERE f.account = ? AND f.kind = 'junk' AND m.indexed = 1 LIMIT ?`, string(account), waitingGroup)
		if err != nil {
			return wrap("index waiting", err)
		}
		if len(junk) == 0 {
			break
		}
		err = s.inGroups(ctx, "unindex junk", len(junk), func(tx execer, from, to int) error {
			for _, id := range junk[from:to] {
				if err := indexRow(ctx, tx, int64(id), nil, false); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return wrap("index waiting", err)
		}
	}
	after := model.MessageID(0)
	for {
		candidate, args := aheadCandidateSQL(r.Since, r.Now, r.CapMB)
		refused, leftOut := r.Refused, r.LeftOut
		if refused == nil {
			refused = []model.MessageID{}
		}
		if leftOut == nil {
			leftOut = []model.FolderID{}
		}
		ids, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM message m INDEXED BY message_waiting
			JOIN folder f ON f.id = m.folder
			WHERE m.account = ? AND m.indexed = 0 AND m.id > ? AND m.body IS NULL AND f.kind != 'junk'
			AND (? OR m.id IN (SELECT value FROM json_each(?)) OR m.folder IN (SELECT value FROM json_each(?))
				OR NOT (`+candidate+`)) ORDER BY m.id LIMIT ?`,
			append(append([]any{string(account), int64(after), r.All, jsonOf(refused), jsonOf(leftOut)}, args...), waitingGroup)...)
		if err != nil {
			return wrap("index waiting", err)
		}
		if len(ids) == 0 {
			return nil
		}
		after = ids[len(ids)-1]
		err = s.inGroups(ctx, "index waiting", len(ids), func(tx execer, from, to int) error {
			for _, id := range ids[from:to] {
				if err := indexRow(ctx, tx, int64(id), nil, false); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return wrap("index waiting", err)
		}
	}
}

// WaitingWithBodies is up to limit of the account's messages holding a body whose words are not in
// the search index (outside Junk): IndexBodies indexes them by their body's words.
func (s *Store) WaitingWithBodies(ctx context.Context, account model.AccountID, limit int) ([]model.MessageID, error) {
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM message m INDEXED BY message_waiting
		JOIN folder f ON f.id = m.folder
		WHERE m.account = ? AND m.indexed = 0 AND m.body IS NOT NULL AND f.kind != 'junk' ORDER BY m.id LIMIT ?`,
		string(account), clampLimit(limit, maxRows))
	return out, wrap("waiting with bodies", err)
}

// IndexText is a message's body's words for the search index, as reading its body found them.
type IndexText struct {
	ID   model.MessageID
	Text string
}

// IndexBodies indexes each message by what is stored and its body's words, in groups; one in Junk
// stays out.
func (s *Store) IndexBodies(ctx context.Context, texts []IndexText) error {
	err := s.inGroups(ctx, "index bodies", len(texts), func(tx execer, from, to int) error {
		for _, t := range texts[from:to] {
			text := t.Text
			if err := indexRow(ctx, tx, int64(t.ID), &text, false); err != nil {
				return err
			}
		}
		return nil
	})
	return wrap("index bodies", err)
}
