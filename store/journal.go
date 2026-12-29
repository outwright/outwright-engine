// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// JournalEntry is one entry of the diagnostics journal: a sync or a send of an account, by its
// code ("" when it worked) and its failure's class. Nothing in it is text from a server or a
// message.
type JournalEntry struct {
	ID      int64
	Time    time.Time
	Account model.AccountID
	Area    string
	Code    string
	Class   model.FailureClass
	// Repeats counts the same failures after it that were not kept as entries of their own.
	Repeats int
}

// AddJournalEntry keeps e, then lets go of every entry not after after (none when after is zero)
// and all but the newest keep. It answers the entry's id.
func (s *Store) AddJournalEntry(ctx context.Context, e JournalEntry, keep int, after time.Time) (int64, error) {
	var id int64
	err := s.write(ctx, "add journal entry", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO diagnostics_journal (time, account, area, code, class)
			VALUES (?, ?, ?, ?, ?)`, e.Time.UnixNano(), string(e.Account), e.Area, e.Code, string(e.Class))
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		if !after.IsZero() {
			if _, err := tx.ExecContext(ctx, `DELETE FROM diagnostics_journal WHERE time <= ?`, after.UnixNano()); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM diagnostics_journal WHERE id <= (
			SELECT id FROM diagnostics_journal ORDER BY id DESC LIMIT 1 OFFSET ?)`, max(0, keep))
		return err
	})
	return id, err
}

// RepeatJournalEntry counts one more failure the same as the entry id's, not kept as an entry of
// its own; an entry let go of meanwhile counts nothing.
func (s *Store) RepeatJournalEntry(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `UPDATE diagnostics_journal SET repeats = repeats + 1 WHERE id = ? AND repeats < ?`, id, maxRepeats)
	return wrap("repeat journal entry", err)
}

// maxRepeats bounds the repeats an entry counts.
const maxRepeats = 1 << 30

// JournalEntries is the journal's entries after after (all when after is zero), newest first:
// those before the entry before (0: from the newest), at most limit. A row that does not read as
// an entry (not of the types written, or of a class not known) is passed over.
func (s *Store) JournalEntries(ctx context.Context, after time.Time, before int64, limit int) ([]JournalEntry, error) {
	from := int64(-1 << 63)
	if !after.IsZero() {
		from = after.UnixNano()
	}
	if before <= 0 {
		before = 1<<63 - 1
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, time, account, area, code, class, repeats FROM diagnostics_journal
		WHERE id < ? AND typeof(time) = 'integer' AND time > ? ORDER BY id DESC LIMIT ?`, before, from, clampLimit(limit, maxRows))
	if err != nil {
		return nil, wrap("journal entries", err)
	}
	defer rows.Close()
	var out []JournalEntry
	for rows.Next() {
		var id, at int64
		var repeats int
		var account, area, code, class any
		if err := rows.Scan(&id, &at, &account, &area, &code, &class, &repeats); err != nil {
			continue
		}
		accountText, ok1 := account.(string)
		areaText, ok2 := area.(string)
		codeText, ok3 := code.(string)
		classText, ok4 := class.(string)
		kind, ok5 := model.ParseFailureClass(classText)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || accountText == "" || at == 0 {
			continue
		}
		out = append(out, JournalEntry{ID: id, Time: time.Unix(0, at).UTC(), Account: model.AccountID(accountText),
			Area: areaText, Code: codeText, Class: kind, Repeats: min(max(repeats, 0), maxRepeats)})
	}
	return out, wrap("journal entries", rows.Err())
}
