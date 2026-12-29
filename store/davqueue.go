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

// PendingEventChange is an event with changes not sent yet: the edits in the order the owner made
// them, and where the server has it ("" before its create landed). Revision counts the owner's
// edits of the event: hand it back with the outcome of the send.
type PendingEventChange struct {
	Event      model.EventID
	Edits      []model.EventEdit
	Href, ETag string
	ICS        []byte
	Calendar   model.CalendarID
	Revision   int
	// QueuedAt is when the change began to wait (zero for one queued before it was kept).
	QueuedAt time.Time
}

// PendingEventChanges is one entry per event of the account with changes not sent yet.
func (s *Store) PendingEventChanges(ctx context.Context, account model.AccountID) ([]PendingEventChange, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, calendar, href, etag, ics, pending_json, revision, queued_at FROM event
		WHERE account = ? AND pending_json IS NOT NULL ORDER BY id LIMIT ?`, string(account), maxRows)
	if err != nil {
		return nil, wrap("pending event changes", err)
	}
	defer rows.Close()
	var out []PendingEventChange
	for rows.Next() {
		var p PendingEventChange
		var href, etag, pending sql.NullString
		var queued int64
		if err := rows.Scan(&p.Event, &p.Calendar, &href, &etag, &p.ICS, &pending, &p.Revision, &queued); err != nil {
			return nil, wrap("pending event changes", err)
		}
		if p.Edits = decodeEdits(pending); len(p.Edits) == 0 {
			continue
		}
		p.Href, p.ETag, p.QueuedAt = href.String, etag.String, queuedAt(queued)
		out = append(out, p)
	}
	return out, wrap("pending event changes", rows.Err())
}

// EventCreateTarget is where a create goes and the object it starts from, chosen at its first
// send and kept, so a send whose answer was lost goes again to the same place with the same UID;
// false before it was chosen.
func (s *Store) EventCreateTarget(ctx context.Context, id model.EventID) (string, []byte, bool, error) {
	var href sql.NullString
	var ics []byte
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT new_href, new_ics FROM event WHERE id = ?`, int64(id)).Scan(&href, &ics)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, wrap("event create target", err)
	}
	// An empty object (Graph keeps none) reads back as nil: the place alone says it was chosen.
	return href.String, ics, href.Valid, nil
}

// SetEventCreateTarget keeps where a still queued create goes; ErrNoSuchEvent when none is queued.
func (s *Store) SetEventCreateTarget(ctx context.Context, id model.EventID, href string, ics []byte) error {
	if ics == nil {
		ics = []byte{}
	}
	return s.write(ctx, "set event create target", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(r.pending) == 0 || r.pending[0].Kind != model.EditCreate {
			return ErrNoSuchEvent
		}
		_, err = tx.ExecContext(ctx, `UPDATE event SET new_href = ?, new_ics = ? WHERE id = ?`, href, ics, r.id)
		return err
	})
}

// EventDone is what the server answered a write that was Revision of the event: where it has the
// object now, its tag, what was written and the series read from it, and the Schedule-Tag ("" for
// none). BuiltOn is the object the write was made from (EventObject): when it is the organiser's
// change from mail held apart, that goes, the server holding it now.
type EventDone struct {
	Revision    int
	Href, ETag  string
	ICS         []byte
	Series      model.EventSeries
	ScheduleTag string
	BuiltOn     []byte
}

// EventChangeDone: the server took the change that was done.Revision. The object is now as sent
// (a delete of the event removes it). If the owner edited since, the server's result is kept (an
// address and a tag now) and the newer change stays queued against it.
func (s *Store) EventChangeDone(ctx context.Context, id model.EventID, done EventDone) error {
	return s.write(ctx, "event change done", func(tx execer) error {
		_, _, err := changeDone(ctx, tx, id, done)
		return err
	})
}

// changeDone is EventChangeDone inside a write; it gives the event as it was before, false when
// it is gone.
func changeDone(ctx context.Context, tx execer, id model.EventID, done EventDone) (eventRow, bool, error) {
	r, err := fetchEvent(ctx, tx, id)
	if errors.Is(err, ErrNoSuchEvent) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if done.BuiltOn != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = NULL WHERE id = ? AND applied_ics = ?`, r.id, done.BuiltOn); err != nil {
			return r, false, err
		}
	}
	if r.revision == done.Revision {
		if r.isDeleted() {
			_, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, r.id)
			return r, true, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET href = ?, etag = ?, ics = ?, pending_json = NULL, new_href = NULL,
			new_ics = NULL, change_failed = 0, attempts = 0, schedule_tag = ? WHERE id = ?`,
			done.Href, nullable(done.ETag), done.ICS, nullable(done.ScheduleTag), r.id); err != nil {
			return r, false, err
		}
		return r, true, saveAndExpand(ctx, tx, r.id, done.Series)
	}
	// The edits up to done.Revision were sent: the ones after them stay queued.
	sent := min(max(done.Revision-(r.revision-len(r.pending)), 0), len(r.pending))
	var pending any
	if left := r.pending[sent:]; len(left) > 0 {
		pending = encodeEdits(left)
	}
	_, err = tx.ExecContext(ctx, `UPDATE event SET href = ?, etag = ?, ics = ?, attempts = 0, new_href = NULL, new_ics = NULL,
		pending_json = ?, schedule_tag = ? WHERE id = ?`, done.Href, nullable(done.ETag), done.ICS, pending, nullable(done.ScheduleTag), r.id)
	return r, true, err
}

// ServerEvent is the server's newer copy a write met (a 412): its tag, bytes, series and
// Schedule-Tag ("" for none).
type ServerEvent struct {
	ETag        string
	ICS         []byte
	Series      model.EventSeries
	ScheduleTag string
}

// EventChangeConflicted: the server held a newer version (a 412). It becomes the event, and the
// owner's edits are held as the conflict, any made while the send was in flight among them, so
// none is sent over the server's change. A queued delete is not sent: the event comes back as the
// server's, marked as a failed change. With nothing queued (the owner discarded the change during
// the send) the server's version is simply taken.
func (s *Store) EventChangeConflicted(ctx context.Context, id model.EventID, server ServerEvent) error {
	return s.write(ctx, "event change conflicted", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		// The server's version stands: an answer whose reply was owed is the owner's to give again.
		if err := clearFailedReply(ctx, tx, r.id, nil); err != nil {
			return err
		}
		if len(r.pending) > 0 {
			var held any
			if !r.isDeleted() {
				held = r.pendingJSON.String
			}
			if _, err := tx.ExecContext(ctx, `UPDATE event SET conflict_json = ? WHERE id = ?`, held, r.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET etag = ?, ics = ?, pending_json = NULL, change_failed = ?, attempts = 0,
			schedule_tag = ? WHERE id = ?`, server.ETag, server.ICS, r.isDeleted(), nullable(server.ScheduleTag), r.id); err != nil {
			return err
		}
		return saveAndExpand(ctx, tx, r.id, server.Series)
	})
}

// EventChangeFailed: the change cannot be sent. It is dropped from the queue and the event marked;
// a newer edit than the one sent stays queued.
func (s *Store) EventChangeFailed(ctx context.Context, id model.EventID, revision int) error {
	return s.write(ctx, "event change failed", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if errors.Is(err, ErrNoSuchEvent) {
			return nil
		}
		if err != nil || r.revision != revision {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET pending_json = NULL, change_failed = 1 WHERE id = ?`, r.id); err != nil {
			return err
		}
		// A refused delete brings the event back.
		if r.isDeleted() && r.readable {
			w, err := currentWindow(ctx, tx)
			if err != nil {
				return err
			}
			_, err = expand(ctx, tx, r.id, r.series, w)
			return err
		}
		return nil
	})
}

// EventChangeAttempted: the server could not take the change that is revision this time (its
// own trouble, not the connection's), with code (kept as the change's last, for the support
// report). It counts the try, at most once per gap (and when the clock
// went back), and gives how many there have been: however often the queue runs, a change the server
// keeps refusing fails only after its tries' time.
func (s *Store) EventChangeAttempted(ctx context.Context, id model.EventID, revision int, code string, now time.Time, gap time.Duration) (int, error) {
	var n int
	err := s.write(ctx, "event change attempted", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE event SET code = ? WHERE id = ? AND revision = ?`, code, int64(id), revision); err != nil {
			return err
		}
		at := now.Unix()
		res, err := tx.ExecContext(ctx, `UPDATE event SET attempts = attempts + 1 WHERE id = ? AND revision = ? AND (attempts = 0 OR
			NOT EXISTS (SELECT 1 FROM event_try t WHERE t.event = event.id AND ? - t.counted_at < ? AND ? >= t.counted_at))`,
			int64(id), revision, at, int64(gap/time.Second), at)
		if err != nil {
			return err
		}
		if counted, err := res.RowsAffected(); err != nil {
			return err
		} else if counted > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO event_try (event, counted_at) VALUES (?, ?)`, int64(id), at); err != nil {
				return err
			}
		}
		err = tx.QueryRowContext(ctx, `SELECT attempts FROM event WHERE id = ?`, int64(id)).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return n, err
}

// ApplyEventConflictAgain queues the owner's held edits, in order, over the server's version,
// which is the one held now. If the owner edited since the conflict, those edits are kept and the
// conflict dropped. ErrReadOnly when the server's version is no longer the owner's to change.
func (s *Store) ApplyEventConflictAgain(ctx context.Context, id model.EventID) error {
	return s.write(ctx, "apply event conflict again", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		var held sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT conflict_json FROM event WHERE id = ?`, r.id).Scan(&held); err != nil {
			return err
		}
		own := decodeEdits(held)
		if len(own) == 0 {
			return nil
		}
		if len(r.pending) > 0 {
			_, err := tx.ExecContext(ctx, `UPDATE event SET conflict_json = NULL, change_failed = 0 WHERE id = ?`, r.id)
			return err
		}
		if !r.readable {
			return ErrUnreadableEvent
		}
		for _, e := range own {
			if !allows(e, r.readOnly, r.series, r.own) {
				return ErrReadOnly
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET conflict_json = NULL, change_failed = 0 WHERE id = ?`, r.id); err != nil {
			return err
		}
		for _, e := range own {
			if e.Kind == model.EditCreate {
				e = model.EventEdit{Kind: model.EditUpdate, Details: e.Details, Rule: e.Rule}
			}
			current, err := fetchEvent(ctx, tx, id)
			if err != nil {
				return err
			}
			if !current.readable {
				break
			}
			if err := queueEdit(ctx, tx, current, current.series, e, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// DiscardEventConflict keeps the server's version: the owner's held edits go.
func (s *Store) DiscardEventConflict(ctx context.Context, id model.EventID) error {
	return s.write(ctx, "discard event conflict", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE event SET conflict_json = NULL WHERE id = ?`, int64(id)); err != nil {
			return err
		}
		return clearFailedReply(ctx, tx, int64(id), nil)
	})
}

// PendingContactChange is a contact with a change not sent yet, and where the server has it (""
// before its create landed). Revision counts the owner's edits: hand it back with the outcome.
type PendingContactChange struct {
	Contact    model.ContactID
	Change     model.ContactChange
	Href, ETag string
	VCard      []byte
	Book       model.AddressBookID
	Revision   int
	// QueuedAt is when the change began to wait (zero for one queued before it was kept).
	QueuedAt time.Time
}

// PendingContactChanges is the account's contacts with a change not sent yet.
func (s *Store) PendingContactChanges(ctx context.Context, account model.AccountID) ([]PendingContactChange, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, address_book, href, etag, vcard, pending_change, revision, queued_at FROM contact
		WHERE account = ? AND pending_change IS NOT NULL ORDER BY id LIMIT ?`, string(account), maxRows)
	if err != nil {
		return nil, wrap("pending contact changes", err)
	}
	defer rows.Close()
	var out []PendingContactChange
	for rows.Next() {
		var p PendingContactChange
		var href, etag sql.NullString
		var change string
		var queued int64
		if err := rows.Scan(&p.Contact, &p.Book, &href, &etag, &p.VCard, &change, &p.Revision, &queued); err != nil {
			return nil, wrap("pending contact changes", err)
		}
		switch p.Change = model.ContactChange(change); p.Change {
		case model.ContactCreate, model.ContactUpdate, model.ContactDelete:
		default:
			continue
		}
		p.Href, p.ETag, p.QueuedAt = href.String, etag.String, queuedAt(queued)
		out = append(out, p)
	}
	return out, wrap("pending contact changes", rows.Err())
}

// ContactCreateTarget is where a create goes and the card it starts from, chosen at its first
// send and kept; false before it was chosen.
func (s *Store) ContactCreateTarget(ctx context.Context, id model.ContactID) (string, []byte, bool, error) {
	var href sql.NullString
	var card []byte
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT new_href, new_card FROM contact WHERE id = ?`, int64(id)).Scan(&href, &card)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, wrap("contact create target", err)
	}
	// An empty card (Graph keeps none) reads back as nil: the place alone says it was chosen.
	return href.String, card, href.Valid, nil
}

// SetContactCreateTarget keeps where a create goes.
func (s *Store) SetContactCreateTarget(ctx context.Context, id model.ContactID, href string, card []byte) error {
	if card == nil {
		card = []byte{}
	}
	_, err := s.exec(ctx, `UPDATE contact SET new_href = ?, new_card = ? WHERE id = ?`, href, card, int64(id))
	return wrap("set contact create target", err)
}

// ContactDone is what the server answered a write that was Revision of the contact. Card is the
// details as read from VCard, so the next edit goes to the right entries; nil when not read.
type ContactDone struct {
	Href, ETag string
	VCard      []byte
	Revision   int
	Card       *model.ContactDetails
}

// ContactChangeDone: the server took the change that was done.Revision. The card is now as sent (a
// delete removes it). If the owner edited since, the server's result is kept (an address and a tag
// now) and the newer change stays queued against it, its entries forgetting their places.
func (s *Store) ContactChangeDone(ctx context.Context, id model.ContactID, done ContactDone) error {
	return s.write(ctx, "contact change done", func(tx execer) error {
		var change, details sql.NullString
		var revision int
		err := tx.QueryRowContext(ctx, `SELECT pending_change, revision, details_json FROM contact WHERE id = ?`, int64(id)).
			Scan(&change, &revision, &details)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		held, readable := decoded[model.ContactDetails](details)
		if revision == done.Revision {
			if change.String == string(model.ContactDelete) {
				_, err := tx.ExecContext(ctx, `DELETE FROM contact WHERE id = ?`, int64(id))
				return err
			}
			var placed any
			if readable {
				if done.Card != nil {
					placed = encoded(held.OriginsAdopted(*done.Card))
				} else {
					placed = encoded(held.WithoutOrigins())
				}
			}
			_, err := tx.ExecContext(ctx, `UPDATE contact SET href = ?, etag = ?, vcard = ?, pending_change = NULL, new_href = NULL,
				new_card = NULL, details_json = COALESCE(?, details_json), change_failed = 0, attempts = 0 WHERE id = ?`,
				done.Href, nullable(done.ETag), done.VCard, placed, int64(id))
			return err
		}
		var placed any
		if readable {
			placed = encoded(held.WithoutOrigins())
		}
		_, err = tx.ExecContext(ctx, `UPDATE contact SET href = ?, etag = ?, vcard = ?, attempts = 0, new_href = NULL, new_card = NULL,
			details_json = COALESCE(?, details_json),
			pending_change = CASE WHEN pending_change = 'create' THEN 'update' ELSE pending_change END WHERE id = ?`,
			done.Href, nullable(done.ETag), done.VCard, placed, int64(id))
		return err
	})
}

// ServerContact is the server's newer card a write met (a 412).
type ServerContact struct {
	ETag    string
	VCard   []byte
	Details model.ContactDetails
}

// ContactChangeConflicted: the server held a newer card (a 412). Its version becomes the contact,
// and the owner's details are held as the conflict, with any edit made while the send was in
// flight, so none is sent over the server's change. A queued delete is not sent: the contact comes
// back as the server's, marked as a failed change. With nothing queued the server's card is taken.
func (s *Store) ContactChangeConflicted(ctx context.Context, id model.ContactID, server ServerContact) error {
	return s.write(ctx, "contact change conflicted", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		switch r.change {
		case model.ContactCreate, model.ContactUpdate:
			var own any
			if mine, ok := decoded[model.ContactDetails](r.details); ok {
				own = encoded(mine.WithoutOrigins())
			}
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET conflict_json = COALESCE(?, details_json) WHERE id = ?`, own, r.id); err != nil {
				return err
			}
		case model.ContactDelete:
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET conflict_json = NULL WHERE id = ?`, r.id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET etag = ?, vcard = ?, details_json = ?, sort_key = ?, name_key = ?, pending_change = NULL,
			change_failed = ?, attempts = 0 WHERE id = ?`, server.ETag, server.VCard, encoded(server.Details), server.Details.SortKey(), server.Details.NameKey(),
			r.change == model.ContactDelete, r.id); err != nil {
			return err
		}
		return reindexContact(ctx, tx, r.id, r.account, server.Details)
	})
}

// ContactChangeFailed: the change cannot be sent. It is dropped from the queue and the contact
// marked; a newer edit than the one sent stays queued.
func (s *Store) ContactChangeFailed(ctx context.Context, id model.ContactID, revision int) error {
	_, err := s.exec(ctx, `UPDATE contact SET pending_change = NULL, change_failed = 1, attempts = 0 WHERE id = ? AND revision = ?`,
		int64(id), revision)
	return wrap("contact change failed", err)
}

// ContactChangeAttempted keeps code as the change's last and counts a try the server could not take this time, at most once per gap
// (and when the clock went back), and gives how many there have been.
func (s *Store) ContactChangeAttempted(ctx context.Context, id model.ContactID, revision int, code string, now time.Time, gap time.Duration) (int, error) {
	var n int
	err := s.write(ctx, "contact change attempted", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET code = ? WHERE id = ? AND revision = ?`, code, int64(id), revision); err != nil {
			return err
		}
		at := now.Unix()
		res, err := tx.ExecContext(ctx, `UPDATE contact SET attempts = attempts + 1 WHERE id = ? AND revision = ? AND (attempts = 0 OR
			NOT EXISTS (SELECT 1 FROM contact_try t WHERE t.contact = contact.id AND ? - t.counted_at < ? AND ? >= t.counted_at))`,
			int64(id), revision, at, int64(gap/time.Second), at)
		if err != nil {
			return err
		}
		if counted, err := res.RowsAffected(); err != nil {
			return err
		} else if counted > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO contact_try (contact, counted_at) VALUES (?, ?)`, int64(id), at); err != nil {
				return err
			}
		}
		err = tx.QueryRowContext(ctx, `SELECT attempts FROM contact WHERE id = ?`, int64(id)).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return n, err
}

// ApplyContactConflictAgain queues the owner's held version over the server's, which is the one
// held now. If the owner edited since the conflict, that edit is kept and the conflict dropped.
// Either way a photo the server did not take goes again.
func (s *Store) ApplyContactConflictAgain(ctx context.Context, id model.ContactID) error {
	return s.write(ctx, "apply contact conflict again", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		own, ok := decoded[model.ContactDetails](r.conflict)
		if !ok {
			return nil
		}
		if r.change != "" {
			_, err := tx.ExecContext(ctx, `UPDATE contact SET conflict_json = NULL, change_failed = 0,
				photo_pending = MAX(photo_pending, photo_failed), photo_failed = 0 WHERE id = ?`, r.id)
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET details_json = ?, sort_key = ?, name_key = ?, conflict_json = NULL, change_failed = 0,
			photo_pending = MAX(photo_pending, photo_failed), photo_failed = 0, pending_change = 'update', revision = revision + 1
			WHERE id = ?`, encoded(own), own.SortKey(), own.NameKey(), r.id); err != nil {
			return err
		}
		return reindexContact(ctx, tx, r.id, r.account, own)
	})
}

// DiscardContactConflict keeps the server's version: the owner's, and a photo of theirs not on the
// server, go.
func (s *Store) DiscardContactConflict(ctx context.Context, id model.ContactID) error {
	_, err := s.exec(ctx, `UPDATE contact SET conflict_json = NULL, photo_pending = 0, photo_failed = 0 WHERE id = ?`, int64(id))
	return wrap("discard contact conflict", err)
}

// EventConflicts is the events holding a conflict (the owner's change met the server's newer
// version), in id order.
func (s *Store) EventConflicts(ctx context.Context) ([]model.EventID, error) {
	return conflictIDs[model.EventID](ctx, s, "event conflicts", `SELECT id FROM event WHERE conflict_json IS NOT NULL ORDER BY id LIMIT ?`)
}

// HeldEventConflict is the owner's changes the event's conflict holds, in order; none without
// one (or one that cannot be read).
func (s *Store) HeldEventConflict(ctx context.Context, id model.EventID) ([]model.EventEdit, error) {
	var held sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT conflict_json FROM event WHERE id = ?`, int64(id)).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchEvent
	}
	if err != nil {
		return nil, wrap("held event conflict", err)
	}
	return decodeEdits(held), nil
}

// ContactConflicts is the contacts holding a conflict (the owner's version met the server's newer
// card), in id order.
func (s *Store) ContactConflicts(ctx context.Context) ([]model.ContactID, error) {
	return conflictIDs[model.ContactID](ctx, s, "contact conflicts", `SELECT id FROM contact WHERE conflict_json IS NOT NULL ORDER BY id LIMIT ?`)
}

func conflictIDs[ID ~int64](ctx context.Context, s *Store, what, query string) ([]ID, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, maxRows)
	if err != nil {
		return nil, wrap(what, err)
	}
	defer rows.Close()
	var out []ID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, wrap(what, err)
		}
		out = append(out, ID(id))
	}
	return out, wrap(what, rows.Err())
}
