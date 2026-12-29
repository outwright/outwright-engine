// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/outwright/outwright-engine/model"
)

// fillJoins is the join links' place in store_fill: at is the last event whose object was read
// again for its meeting link, until the newest event when the migration ran (joinsMigration).
const fillJoins = "joins"

// opJoins is the write gate's name of a group of the join links' fill.
const opJoins = "fill join links"

// joinsMigration marks the events kept before their meeting links were read (EventDetails.JoinURL)
// for the upkeep to read once (joinsStep). It is a migration: once released it never changes.
const joinsMigration = `INSERT INTO store_fill (step, at, until, cleared, done)
	SELECT 'joins', 0, COALESCE(MAX(id), 0), 1, MAX(id) IS NULL FROM event`

// joinMarks are what a calendar object holds when it may carry a meeting link (CONFERENCE and
// Google's X-GOOGLE-CONFERENCE, Teams' property, Graph's onlineMeeting) or Outlook's
// X-MICROSOFT-DISALLOW-COUNTER.
const joinMarks = `(instr(e.ics, 'CONFERENCE') > 0 OR instr(e.ics, 'SKYPETEAMSMEETINGURL') > 0 OR instr(e.ics, 'onlineMeeting') > 0
	OR instr(e.ics, 'DISALLOW-COUNTER') > 0)`

// proposalsFillMigration runs the join links' fill again from the start: it now also reads whether
// the organiser forbids proposals of a new time (EventDetails.NoProposals). It is a migration:
// once released it never changes.
const proposalsFillMigration = `UPDATE store_fill SET at = 0, until = (SELECT COALESCE(MAX(id), 0) FROM event), cleared = 1,
	done = (SELECT MAX(id) IS NULL FROM event) WHERE step = 'joins'`

// heldObject is an event of a join links' group whose object may carry a link.
type heldObject struct {
	id              int64
	object          []byte
	series, pending sql.NullString
	graph           bool
}

// graphRefetchMigration forgets the change key of each Graph account's event: they were fetched
// before onlineMeeting was asked for, and the next sync fetches each once more with it. An event
// whose owner's change is not settled keeps its key (the server's copy comes back with it settled).
// It is a migration: once released it never changes.
const graphRefetchMigration = `UPDATE event SET etag = NULL
	WHERE href IS NOT NULL AND pending_json IS NULL AND conflict_json IS NULL AND change_failed = 0
	AND account IN (SELECT id FROM account WHERE json_extract(data, '$.calendarVia') = 'graph')`

// joinsStep is one group of the join links' fill: the next events whose objects may carry a
// meeting link are read again by seriesOf (the composition's calendar mapping), each link set on
// the series and its overrides as shown, nothing else of it changed, and the series laid out again
// (but one the owner deleted, waiting to be sent). Without a reader it leaves the fill.
func (s *Store) joinsStep(seriesOf func(object []byte, graph bool) (model.EventSeries, bool)) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if seriesOf == nil {
			return true, nil
		}
		return s.stepGroup(ctx, opJoins, func(tx execer, n int) (bool, error) {
			r, err := fillRangeOf(ctx, tx, fillJoins)
			if err != nil || r.done {
				return r.done, err
			}
			var last int64
			var got int
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0), COUNT(*) FROM (SELECT id FROM event
				WHERE id > ? AND id <= ? ORDER BY id LIMIT ?)`, r.at, r.until, n).Scan(&last, &got); err != nil {
				return false, err
			}
			if got == 0 {
				_, err := tx.ExecContext(ctx, `UPDATE store_fill SET at = until, done = 1 WHERE step = ?`, fillJoins)
				return true, err
			}
			held, err := heldObjects(ctx, tx, r.at, last)
			if err != nil {
				return false, err
			}
			if err := fillJoinsOf(ctx, tx, held, seriesOf); err != nil {
				return false, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE store_fill SET at = ? WHERE step = ?`, last, fillJoins)
			return false, err
		})
	}
}

// heldObjects are the events after at up to last whose objects may carry a meeting link.
func heldObjects(ctx context.Context, tx execer, at, last int64) ([]heldObject, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.ics, e.series_json, e.pending_json,
		COALESCE(json_extract(a.data, '$.calendarVia'), '') = ? FROM event e LEFT JOIN account a ON a.id = e.account
		WHERE e.id > ? AND e.id <= ? AND e.ics IS NOT NULL AND `+joinMarks+` ORDER BY e.id`,
		string(model.CalendarViaGraph), at, last)
	if err != nil {
		return nil, err
	}
	var out []heldObject
	for rows.Next() {
		var h heldObject
		if err := rows.Scan(&h.id, &h.object, &h.series, &h.pending, &h.graph); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, h)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// fillJoinsOf sets each held event's links from its object, read again, and lays it out again.
func fillJoinsOf(ctx context.Context, tx execer, held []heldObject, seriesOf func([]byte, bool) (model.EventSeries, bool)) error {
	var w *Window
	for _, h := range held {
		fresh, ok := seriesOf(h.object, h.graph)
		if !ok {
			continue
		}
		shown, ok := decodeSeries(h.series)
		if !ok || !withJoinLinks(&shown, fresh) {
			continue
		}
		if err := saveSeries(ctx, tx, shown, h.id); err != nil {
			return err
		}
		if slices.ContainsFunc(decodeEdits(h.pending), isWholeDelete) {
			continue
		}
		if w == nil {
			current, err := currentWindow(ctx, tx)
			if err != nil {
				return err
			}
			w = &current
		}
		if _, err := expand(ctx, tx, h.id, shown, *w); err != nil {
			return err
		}
	}
	return nil
}

// withJoinLinks sets the series' links and its organiser's "no proposals" from fresh's (its
// base's on the base, each override's on the override of the same occurrence) and is whether any
// changed.
func withJoinLinks(shown *model.EventSeries, fresh model.EventSeries) bool {
	type read struct {
		link        string
		noProposals bool
	}
	changed := false
	if shown.Base != nil && fresh.Base != nil &&
		(shown.Base.JoinURL != fresh.Base.JoinURL || shown.Base.NoProposals != fresh.Base.NoProposals) {
		base := *shown.Base
		base.JoinURL, base.NoProposals = fresh.Base.JoinURL, fresh.Base.NoProposals
		shown.Base, changed = &base, true
	}
	reads := make(map[model.EventTime]read, len(fresh.Overrides))
	for _, o := range fresh.Overrides {
		reads[o.RecurrenceID] = read{o.Details.JoinURL, o.Details.NoProposals}
	}
	for i, o := range shown.Overrides {
		r, ok := reads[o.RecurrenceID]
		if ok && (o.Details.JoinURL != r.link || o.Details.NoProposals != r.noProposals) {
			shown.Overrides[i].Details.JoinURL, shown.Overrides[i].Details.NoProposals, changed = r.link, r.noProposals, true
		}
	}
	return changed
}
