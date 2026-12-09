// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// JournalEntry is one entry of the diagnostics journal: a sync or a send of an account, by its
// code ("" when it worked). Nothing in it is text from a server or a message.
type JournalEntry struct {
	ID        int64
	Time      time.Time
	Account   model.AccountID
	Area      string
	Code      string
	Retryable bool
}

// AddJournalEntry keeps e, then lets go of every entry not after after (none when after is zero)
// and all but the newest keep.
func (s *Store) AddJournalEntry(ctx context.Context, e JournalEntry, keep int, after time.Time) error {
	return s.write(ctx, "add journal entry", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO diagnostics_journal (time, account, area, code, retryable)
			VALUES (?, ?, ?, ?, ?)`, e.Time.UnixNano(), string(e.Account), e.Area, e.Code, e.Retryable); err != nil {
			return err
		}
		if !after.IsZero() {
			if _, err := tx.ExecContext(ctx, `DELETE FROM diagnostics_journal WHERE time <= ?`, after.UnixNano()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM diagnostics_journal WHERE id <= (
			SELECT id FROM diagnostics_journal ORDER BY id DESC LIMIT 1 OFFSET ?)`, max(0, keep))
		return err
	})
}

// JournalEntries is the journal's entries after after (all when after is zero), newest first:
// those before the entry before (0: from the newest), at most limit. A row that does not read as
// an entry (not of the types written) is passed over.
func (s *Store) JournalEntries(ctx context.Context, after time.Time, before int64, limit int) ([]JournalEntry, error) {
	from := int64(-1 << 63)
	if !after.IsZero() {
		from = after.UnixNano()
	}
	if before <= 0 {
		before = 1<<63 - 1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, time, account, area, code, retryable FROM diagnostics_journal
		WHERE id < ? AND typeof(time) = 'integer' AND time > ? ORDER BY id DESC LIMIT ?`, before, from, clampLimit(limit, maxRows))
	if err != nil {
		return nil, wrap("journal entries", err)
	}
	defer rows.Close()
	var out []JournalEntry
	for rows.Next() {
		var id, at int64
		var account, area, code, retry any
		if err := rows.Scan(&id, &at, &account, &area, &code, &retry); err != nil {
			continue
		}
		accountText, ok1 := account.(string)
		areaText, ok2 := area.(string)
		codeText, ok3 := code.(string)
		flag, ok4 := retry.(int64)
		if !ok1 || !ok2 || !ok3 || !ok4 || accountText == "" || at == 0 {
			continue
		}
		out = append(out, JournalEntry{ID: id, Time: time.Unix(0, at).UTC(), Account: model.AccountID(accountText),
			Area: areaText, Code: codeText, Retryable: flag != 0})
	}
	return out, wrap("journal entries", rows.Err())
}
