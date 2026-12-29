// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Proposals of a new time for a meeting (RFC 5546 › 3.2.7, COUNTER; Graph's proposedNewTime).
// The organiser's side keeps each guest's proposal by mail in the proposal table, one per guest
// and scope; Graph's are in the event's details as the server holds them. A proposal the owner
// accepted or declined is kept as declined, so the same one coming back (Graph's stays until
// Exchange drops it) is not shown again. The guest's side keeps the time the owner proposed in
// own_proposal. Either is current until the meeting's SEQUENCE at its scope passes the one it was
// made on: the organiser's new invitation makes it stale.

// Proposal is a guest's proposal of a new time for the owner's meeting. Sequence is the SEQUENCE
// of the guest's copy it was made on; ByMail: it came by mail (a COUNTER), not from Graph.
type Proposal struct {
	Guest string
	Scope model.EditScope
	model.EventProposal
	Sequence int
	Stamp    time.Time
	ByMail   bool
}

// OwnProposal is the time the owner proposed on an invitation; Declined: the organiser turned it
// down (a DECLINECOUNTER).
type OwnProposal struct {
	Scope model.EditScope
	model.EventProposal
	Declined bool
}

// scopeKey is a scope as the tables key it: the occurrence encoded, "" for the event.
func scopeKey(scope model.EditScope) string {
	if scope.Occurrence == nil {
		return ""
	}
	return encoded(*scope.Occurrence)
}

func scopeOfKey(key string) model.EditScope {
	if key == "" {
		return model.EditScope{}
	}
	t, ok := decoded[model.EventTime](sql.NullString{String: key, Valid: true})
	if !ok {
		return model.EditScope{}
	}
	return model.EditScope{Occurrence: &t}
}

// detailsAt is the details shown for the scope: the occurrence's override, else the series.
func detailsAt(s model.EventSeries, scope model.EditScope) (model.EventDetails, bool) {
	if scope.Occurrence != nil {
		for _, o := range s.Overrides {
			if o.RecurrenceID == *scope.Occurrence {
				return o.Details, true
			}
		}
	}
	return lead(s)
}

// TakeProposal keeps a guest's proposal by mail when the event is the owner's meeting, the scope
// is it or one of its occurrences, the guest is on it there, and the proposal is not older than
// the meeting held there nor than one kept before (a lower SEQUENCE, or the same and an earlier
// DTSTAMP). True when kept.
func (s *Store) TakeProposal(ctx context.Context, id model.EventID, p Proposal) (bool, error) {
	guest := strings.ToLower(strings.TrimSpace(p.Guest))
	taken := false
	err := s.write(ctx, "take proposal", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.isDeleted() || !r.readable || guest == "" {
			return nil
		}
		if p.Scope.Occurrence != nil && !isOccurrence(*p.Scope.Occurrence, r.series) {
			return nil
		}
		d, ok := detailsAt(r.series, p.Scope)
		if !ok || d.Organizer == "" || !model.IsOrganizer(d, r.own) ||
			!slices.ContainsFunc(d.Attendees, func(a model.Attendee) bool { return strings.EqualFold(a.Email, guest) }) ||
			sequenceAt(r.series, p.Scope.Occurrence) > p.Sequence {
			return nil
		}
		key := scopeKey(p.Scope)
		var heldSequence int
		var heldStamp sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT sequence, stamp FROM proposal WHERE event = ? AND guest = ? AND scope = ?`,
			r.id, guest, key).Scan(&heldSequence, &heldStamp)
		switch {
		case err == nil:
			later := !p.Stamp.IsZero() && (!heldStamp.Valid || p.Stamp.Unix() > heldStamp.Int64)
			if p.Sequence < heldSequence || (p.Sequence == heldSequence && !later) {
				return nil
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		var stamp any
		if !p.Stamp.IsZero() {
			stamp = p.Stamp.Unix()
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO proposal (event, guest, scope, start_json, end_json, note, sequence, stamp, by_mail, declined)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`, r.id, guest, key, encoded(p.Start), encoded(p.End), model.EditComment(p.Note),
			p.Sequence, stamp, p.ByMail)
		taken = err == nil
		return err
	})
	return taken, err
}

// Proposals are the event's current proposals, one per guest and scope: those kept by mail, then
// Graph's from the details where no mail one is kept; none declined, none made stale by a newer
// SEQUENCE.
func (s *Store) Proposals(ctx context.Context, id model.EventID) ([]Proposal, error) {
	r, err := fetchEvent(ctx, s.readDB(ctx), id)
	if errors.Is(err, ErrNoSuchEvent) {
		return nil, nil
	}
	if err != nil {
		return nil, wrap("proposals", err)
	}
	if r.isDeleted() {
		return nil, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT guest, scope, start_json, end_json, note, sequence, stamp, by_mail, declined
		FROM proposal WHERE event = ? ORDER BY guest, scope`, r.id)
	if err != nil {
		return nil, wrap("proposals", err)
	}
	defer rows.Close()
	type slot struct{ guest, scope string }
	held := map[slot]bool{}
	var declined []Proposal
	var out []Proposal
	for rows.Next() {
		var (
			guest, key, note  string
			start, end        sql.NullString
			sequence          int
			stamp             sql.NullInt64
			byMail, isDropped bool
		)
		if err := rows.Scan(&guest, &key, &start, &end, &note, &sequence, &stamp, &byMail, &isDropped); err != nil {
			return nil, wrap("proposals", err)
		}
		p := Proposal{Guest: guest, Scope: scopeOfKey(key), Sequence: sequence, ByMail: byMail}
		p.Start, _ = decoded[model.EventTime](start)
		p.End, _ = decoded[model.EventTime](end)
		p.Note = note
		if stamp.Valid {
			p.Stamp = time.Unix(stamp.Int64, 0).UTC()
		}
		if isDropped {
			declined = append(declined, p)
			continue
		}
		if p.Sequence < sequenceAt(r.series, p.Scope.Occurrence) {
			continue
		}
		held[slot{guest, key}] = true
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("proposals", err)
	}
	fromServer := func(d model.EventDetails, scope model.EditScope) {
		for _, g := range d.Proposals {
			guest := strings.ToLower(g.Guest)
			key := scopeKey(scope)
			if held[slot{guest, key}] || slices.ContainsFunc(declined, func(p Proposal) bool {
				return p.Guest == guest && scopeKey(p.Scope) == key && p.Start == g.Start && p.End == g.End
			}) {
				continue
			}
			held[slot{guest, key}] = true
			out = append(out, Proposal{Guest: guest, Scope: scope, EventProposal: g.EventProposal, Sequence: d.Sequence})
		}
	}
	if r.series.Base != nil {
		fromServer(*r.series.Base, model.EditScope{})
	}
	for _, o := range r.series.Overrides {
		fromServer(o.Details, model.EditScope{Occurrence: &o.RecurrenceID})
	}
	return out, nil
}

// DeclineProposal puts the guest's proposal at that time out of the shown ones, the owner having
// accepted or declined it: kept as declined, so the same one (Graph's, until Exchange drops it)
// does not show again; a new one from the guest does.
func (s *Store) DeclineProposal(ctx context.Context, id model.EventID, guest string, scope model.EditScope, p model.EventProposal) error {
	return s.write(ctx, "decline proposal", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO proposal (event, guest, scope, start_json, end_json, note, sequence, declined)
			VALUES (?, ?, ?, ?, ?, '', ?, 1)
			ON CONFLICT (event, guest, scope) DO UPDATE SET declined = 1, start_json = excluded.start_json, end_json = excluded.end_json`,
			r.id, strings.ToLower(strings.TrimSpace(guest)), scopeKey(scope), encoded(p.Start), encoded(p.End), sequenceAt(r.series, scope.Occurrence))
		return err
	})
}

// keepOwnProposal is, as an answer is queued, the time the owner proposes with it; an answer
// without one drops what was proposed for that scope.
func keepOwnProposal(ctx context.Context, tx execer, r eventRow, e model.EventEdit) error {
	key := scopeKey(e.Scope)
	if e.Proposal == nil {
		_, err := tx.ExecContext(ctx, `DELETE FROM own_proposal WHERE event = ? AND scope = ?`, r.id, key)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO own_proposal (event, scope, start_json, end_json, note, sequence, declined)
		VALUES (?, ?, ?, ?, ?, ?, 0)`, r.id, key, encoded(e.Proposal.Start), encoded(e.Proposal.End),
		model.EditComment(e.Proposal.Note), sequenceAt(r.series, e.Scope.Occurrence))
	return err
}

// OwnProposal is the time the owner proposed on the invitation, the event's own before an
// occurrence's; false when none is current.
func (s *Store) OwnProposal(ctx context.Context, id model.EventID) (OwnProposal, bool, error) {
	r, err := fetchEvent(ctx, s.readDB(ctx), id)
	if errors.Is(err, ErrNoSuchEvent) {
		return OwnProposal{}, false, nil
	}
	if err != nil {
		return OwnProposal{}, false, wrap("own proposal", err)
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT scope, start_json, end_json, note, sequence, declined FROM own_proposal
		WHERE event = ? ORDER BY scope`, r.id)
	if err != nil {
		return OwnProposal{}, false, wrap("own proposal", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			key, note  string
			start, end sql.NullString
			sequence   int
			declined   bool
		)
		if err := rows.Scan(&key, &start, &end, &note, &sequence, &declined); err != nil {
			return OwnProposal{}, false, wrap("own proposal", err)
		}
		p := OwnProposal{Scope: scopeOfKey(key), Declined: declined}
		if sequence < sequenceAt(r.series, p.Scope.Occurrence) {
			continue
		}
		p.Start, _ = decoded[model.EventTime](start)
		p.End, _ = decoded[model.EventTime](end)
		p.Note = note
		return p, true, nil
	}
	return OwnProposal{}, false, wrap("own proposal", rows.Err())
}

// MarkOwnProposalDeclined records the organiser's refusal (a DECLINECOUNTER) of the owner's
// proposal for that scope.
func (s *Store) MarkOwnProposalDeclined(ctx context.Context, id model.EventID, scope model.EditScope) error {
	return s.write(ctx, "own proposal declined", func(tx execer) error {
		_, err := tx.ExecContext(ctx, `UPDATE own_proposal SET declined = 1 WHERE event = ? AND scope = ?`, int64(id), scopeKey(scope))
		return err
	})
}

// Propose queues the owner's answer to an invitation with a proposal of a new time, kept as the
// owner's proposal at once; refused as Respond is.
func (s *Store) Propose(ctx context.Context, id model.EventID, response model.Response, scope model.EditScope, sendReply bool,
	comment string, proposal model.EventProposal) error {
	proposal.Note = model.EditComment(proposal.Note)
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditRespond, Response: response, Scope: scope, SendReply: sendReply,
		Comment: model.EditComment(comment), Proposal: &proposal})
}

// QueueMeetingMails keeps the mails (a forwarded invitation, a DECLINECOUNTER) in the account's
// Drafts and queues them to be sent, or owes them while it has no Drafts, as a meeting's mails
// are (QueueOwedMeetingMails).
func (s *Store) QueueMeetingMails(ctx context.Context, account model.AccountID, mails []MeetingMail) error {
	return s.write(ctx, "queue meeting mails", func(tx execer) error {
		_, err := queueOrOwe(ctx, tx, string(account), mails)
		return err
	})
}
