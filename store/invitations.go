// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on invitations.
const (
	// maxAwaiting is the most invitations taken again at once.
	maxAwaiting = 1_000
	// maxServerReplied is the most scopes kept as answered by the server; past it the oldest go.
	maxServerReplied = 1_000
	// maxTitle is the most characters of a meeting's title kept with its message.
	maxTitle = 1_000
	// maxReminder is the longest own reminder, in minutes: a year.
	maxReminder = 525_600
)

// EventObject is the calendar object the event is held as: its create while that is not on the
// server, else the organiser's last change from mail while the server's copy is older, else the
// server's; nil for none.
func (s *Store) EventObject(ctx context.Context, id model.EventID) ([]byte, error) {
	var ics, newICS, applied []byte
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT ics, new_ics, applied_ics FROM event WHERE id = ?`, int64(id)).Scan(&ics, &newICS, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrap("event object", err)
	}
	for _, b := range [][]byte{newICS, applied} {
		if b != nil {
			return b, nil
		}
	}
	return ics, nil
}

// ServerSchedules is whether the account's CalDAV server schedules (RFC 6638 › 2), as it last
// said: it sends the owner's answers itself. True until it has been asked.
func (s *Store) ServerSchedules(ctx context.Context, account model.AccountID) (bool, error) {
	var schedules bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT schedules FROM caldav_scheduling WHERE account = ?`, string(account)).Scan(&schedules)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return schedules, wrap("server schedules", err)
}

// SetServerSchedules keeps whether the account's CalDAV server schedules.
func (s *Store) SetServerSchedules(ctx context.Context, account model.AccountID, schedules bool) error {
	_, err := s.exec(ctx, `INSERT INTO caldav_scheduling (account, schedules) VALUES (?, ?)
		ON CONFLICT (account) DO UPDATE SET schedules = excluded.schedules`, string(account), schedules)
	return wrap("set server schedules", err)
}

// IsOnServer is whether the event's copy is on the server: false only while its create has not
// landed (and for no such event).
func (s *Store) IsOnServer(ctx context.Context, id model.EventID) (bool, error) {
	var on bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT href IS NOT NULL FROM event WHERE id = ?`, int64(id)).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return on, wrap("is on server", err)
}

// EventOrigin is who wrote the event's calendar object; false for no such event.
func (s *Store) EventOrigin(ctx context.Context, id model.EventID) (model.CopyOrigin, bool, error) {
	var origin string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT origin FROM event WHERE id = ?`, int64(id)).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("event origin", err)
	}
	if model.CopyOrigin(origin) == model.OriginApp {
		return model.OriginApp, true, nil
	}
	return model.OriginServer, true, nil
}

// IsCalledOff is whether the account had mail calling off the whole meeting with this UID at
// sequence or later: an invitation to it taken after that (one moved out of Junk) does not bring
// it back.
func (s *Store) IsCalledOff(ctx context.Context, account model.AccountID, uid string, sequence int) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM invitation_message i JOIN message m ON m.id = i.message
		WHERE m.account = ? AND i.uid = ? AND i.method = 'CANCEL' AND i.recurrence_id_json IS NULL AND i.sequence >= ?`,
		string(account), uid, sequence).Scan(&n)
	return n > 0, wrap("is called off", err)
}

// liveEvent is the account's event with this UID in its own calendars that is not a queued delete.
func liveEvent(ctx context.Context, tx execer, account, uid string) (int64, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, pending_json FROM event WHERE account = ? AND uid = ? ORDER BY id LIMIT ?`,
		account, uid, maxFindRows)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var pending sql.NullString
		if err := rows.Scan(&id, &pending); err != nil {
			return 0, false, err
		}
		if !slices.ContainsFunc(decodeEdits(pending), isWholeDelete) {
			return id, true, nil
		}
	}
	return 0, false, rows.Err()
}

// InvitationEvent is the account's event with this UID that is not a queued delete, with or
// without an occurrence in the window: the event an invitation in mail is about.
func (s *Store) InvitationEvent(ctx context.Context, account model.AccountID, uid string) (model.EventID, bool, error) {
	var id int64
	var ok bool
	err := s.read(ctx, "invitation event", func(tx execer) (err error) {
		id, ok, err = liveEvent(ctx, tx, string(account), uid)
		return err
	})
	return model.EventID(id), ok, err
}

// IsInvitationRecorded is whether the message's invitation was taken, and does not wait for the
// account's calendars.
func (s *Store) IsInvitationRecorded(ctx context.Context, message model.MessageID) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM invitation_message WHERE message = ? AND awaiting_calendar = 0`, int64(message)).Scan(&n)
	return n > 0, wrap("is invitation recorded", err)
}

// HasInvitationRecord is whether the intake ran for the message at all: taken, unreadable, or
// waiting for a calendar sync.
func (s *Store) HasInvitationRecord(ctx context.Context, message model.MessageID) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM invitation_message WHERE message = ?`, int64(message)).Scan(&n)
	return n > 0, wrap("has invitation record", err)
}

func requireMessage(ctx context.Context, tx execer, message model.MessageID) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM message WHERE id = ?`, int64(message)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchMessage
	}
	return err
}

// RecordUnreadableInvitation keeps a message marked as an invitation whose calendar part does not
// read as iTIP as taken (no method: Invitation gives false), never read again.
func (s *Store) RecordUnreadableInvitation(ctx context.Context, message model.MessageID) error {
	return s.write(ctx, "record unreadable invitation", func(tx execer) error {
		if err := requireMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO invitation_message (message, method, uid, sequence, applied)
			VALUES (?, '', '', 0, 0)`, int64(message))
		return err
	})
}

func messageIDs(ctx context.Context, tx execer, query string, args ...any) ([]model.MessageID, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var id model.MessageID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// InvitationsAwaitingIntake is the account's invitations held with their body and not taken yet
// (the intake failed, it was moved out of Junk, or it waits for the account's calendars), newest
// first, at most limit. Without waitingForCalendars, only those with no record.
func (s *Store) InvitationsAwaitingIntake(ctx context.Context, account model.AccountID, limit int, waitingForCalendars bool) ([]model.MessageID, error) {
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT m.id FROM message m LEFT JOIN invitation_message i ON i.message = m.id
		WHERE m.account = ? AND m.is_invitation = 1 AND m.body IS NOT NULL AND (i.message IS NULL OR (? AND i.awaiting_calendar = 1))
		ORDER BY m.date DESC, m.id DESC LIMIT ?`, string(account), waitingForCalendars, clampLimit(limit, maxAwaiting))
	return out, wrap("invitations awaiting intake", err)
}

// InvitationsWithoutBody is the folder's invitations held without their body, newest first, at
// most limit.
func (s *Store) InvitationsWithoutBody(ctx context.Context, folder model.FolderID, limit int) ([]model.MessageID, error) {
	out, err := messageIDs(ctx, s.readDB(ctx), `SELECT id FROM message WHERE folder = ? AND is_invitation = 1 AND body IS NULL AND uid > 0
		ORDER BY date DESC, id DESC LIMIT ?`, int64(folder), clampLimit(limit, maxAwaiting))
	return out, wrap("invitations without body", err)
}

// retakeLeavingJunk: an invitation the intake refused in Junk is an invitation like any other once
// the owner moves it to a folder that is read (not Junk or Trash): its record goes, and it is
// taken again.
func retakeLeavingJunk(ctx context.Context, tx execer, message, to int64, from source) error {
	if from.kind != model.FolderJunk {
		return nil
	}
	var kind string
	if err := tx.QueryRowContext(ctx, `SELECT kind FROM folder WHERE id = ?`, to).Scan(&kind); err != nil {
		return err
	}
	if k := model.FolderKind(kind); k == model.FolderJunk || k == model.FolderTrash {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM invitation_message WHERE message = ? AND applied = 0`, message)
	return err
}

// SettleOrganiserChange settles the queued change of revision without a write: the server
// applied the organiser's change from mail itself, or refused to take it (RFC 6638 › 3.2.2.1).
// The change stays shown until the server's copy catches up; a change queued since is sent.
func (s *Store) SettleOrganiserChange(ctx context.Context, id model.EventID, revision int) error {
	_, err := s.exec(ctx, `UPDATE event SET pending_json = NULL, change_failed = 0, attempts = 0 WHERE id = ? AND revision = ?`,
		int64(id), revision)
	return wrap("settle organiser change", err)
}

// HoldOrganiserChange: after the owner's edits were written onto the server's copy because the
// server refused the organiser's change, that change with the edits on it (ics, read as series)
// is held and shown again, with any edit queued since on top. Nothing when a later change from
// mail is queued: that one is shown already, and written next.
func (s *Store) HoldOrganiserChange(ctx context.Context, id model.EventID, ics []byte, series model.EventSeries) error {
	return s.write(ctx, "hold organiser change", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(r.pending, func(e model.EventEdit) bool { return e.Kind == model.EditOrganiserChange }) {
			return nil
		}
		shown := onTop(series, r.pending, r.own)
		if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = ? WHERE id = ?`, ics, r.id); err != nil {
			return err
		}
		return saveAndExpand(ctx, tx, r.id, shown)
	})
}

// onTop is the series with the edits applied in order, up to one that deletes it.
func onTop(series model.EventSeries, edits []model.EventEdit, own []string) model.EventSeries {
	shown := series
	for _, e := range edits {
		next, ok := applyEdit(e, shown, own)
		if !ok {
			break
		}
		shown = next
	}
	return shown
}

// RetryEventReply queues again the owner's current answer for the part of the event whose reply
// mail could not be queued (sent to the server once more, which then queues its reply), and the
// event no longer shows as failed. Never an older answer than the one shown: with no answer there
// now, the held failure just goes. ErrNoSuchFolder while the account has no Drafts folder; nothing
// for an event without such a failure.
func (s *Store) RetryEventReply(ctx context.Context, id model.EventID) error {
	return s.write(ctx, "retry event reply", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		var held sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT failed_reply_json FROM event WHERE id = ?`, r.id).Scan(&held); err != nil {
			return err
		}
		edits := decodeEdits(held)
		if len(edits) == 0 || edits[0].Kind != model.EditRespond || !r.readable {
			return nil
		}
		if _, ok, err := draftsFolder(ctx, tx, r.account); err != nil {
			return err
		} else if !ok {
			return ErrNoSuchFolder
		}
		if err := clearFailedReply(ctx, tx, r.id, nil); err != nil {
			return err
		}
		scope := edits[0].Scope
		current, ok := ownAnswer(r.series, scope, r.own)
		if !ok || current == model.ResponseNeedsAction {
			return nil
		}
		return queueEdit(ctx, tx, r, r.series, model.EventEdit{Kind: model.EditRespond, Response: current, Scope: scope, SendReply: true}, true)
	})
}

// ownAnswer is the owner's answer shown for the whole event (its lead details), or one occurrence.
func ownAnswer(s model.EventSeries, scope model.EditScope, own []string) (model.Response, bool) {
	var d model.EventDetails
	var ok bool
	if scope.Occurrence == nil {
		d, ok = lead(s)
	} else {
		var o model.EventOverride
		o, ok = model.OwnOverride(*scope.Occurrence, s, splitZone)
		d = o.Details
	}
	if !ok {
		return 0, false
	}
	me, ok := model.OwnAttendee(d, own)
	return me.Response, ok
}

// clearFailedReply drops the held failed reply: always (scope nil), or when an answer for scope
// covers it (the whole event covers every part; an occurrence only itself).
func clearFailedReply(ctx context.Context, tx execer, id int64, scope *model.EditScope) error {
	if scope != nil && scope.Occurrence != nil {
		var held sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT failed_reply_json FROM event WHERE id = ?`, id).Scan(&held); err != nil {
			return err
		}
		edits := decodeEdits(held)
		if len(edits) == 0 || edits[0].Kind != model.EditRespond || !sameScope(edits[0].Scope, *scope) {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE event SET failed_reply_json = NULL WHERE id = ?`, id)
	return err
}

func serverReplied(ctx context.Context, tx execer, id int64) ([]model.EditScope, error) {
	var text sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT server_replied_json FROM event WHERE id = ?`, id).Scan(&text); err != nil {
		return nil, err
	}
	scopes, _ := decoded[[]model.EditScope](text)
	return scopes, nil
}

// markServerReplied: the answer for scope was sent by the server although it was to go without a
// response.
func markServerReplied(ctx context.Context, tx execer, id int64, scope model.EditScope) error {
	held, err := serverReplied(ctx, tx, id)
	if err != nil {
		return err
	}
	scopes := []model.EditScope{{}}
	if scope.Occurrence != nil {
		scopes = append(slices.DeleteFunc(held, func(s model.EditScope) bool { return sameScope(s, scope) }), scope)
		scopes = scopes[max(0, len(scopes)-maxServerReplied):]
	}
	_, err = tx.ExecContext(ctx, `UPDATE event SET server_replied_json = ? WHERE id = ?`, encoded(scopes), id)
	return err
}

// clearServerReplied: a newer answer for scope is queued, and what the server sent for it before
// no longer stands. The whole event covers every part; an occurrence only itself and the whole
// event's mark.
func clearServerReplied(ctx context.Context, tx execer, id int64, scope model.EditScope) error {
	var kept []model.EditScope
	if scope.Occurrence != nil {
		held, err := serverReplied(ctx, tx, id)
		if err != nil {
			return err
		}
		kept = slices.DeleteFunc(held, func(s model.EditScope) bool { return s.Occurrence == nil || sameScope(s, scope) })
	}
	var value any
	if len(kept) > 0 {
		value = encoded(kept)
	}
	_, err := tx.ExecContext(ctx, `UPDATE event SET server_replied_json = ? WHERE id = ?`, value, id)
	return err
}

func draftsFolder(ctx context.Context, tx execer, account string) (int64, bool, error) {
	id, err := folderOfKind(ctx, tx, account, model.FolderDrafts)
	if errors.Is(err, ErrNoSuchFolder) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// Respond queues the owner's answer to an invitation, shown at once; two answers are two edits,
// each owed its own reply. Declining the whole event hides it (it stays held); one occurrence
// declined is not shown either. ErrReadOnly unless the event is an invitation in a writable
// calendar. comment, the owner's note to the organiser, goes with the reply.
func (s *Store) Respond(ctx context.Context, id model.EventID, response model.Response, scope model.EditScope, sendReply bool, comment string) error {
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditRespond, Response: response, Scope: scope, SendReply: sendReply,
		Comment: model.EditComment(comment)})
}

// SetOwnReminder is the owner's own reminder on an invitation, minutes before the start (at most a
// year); nil for none. Refused as Respond is.
func (s *Store) SetOwnReminder(ctx context.Context, id model.EventID, minutes *int, scope model.EditScope) error {
	if minutes != nil {
		minutes = ptrTo(min(max(*minutes, 0), maxReminder))
	}
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditOwnReminder, Reminder: minutes, Scope: scope})
}

// QueueForward queues the owner's forward of an invitation to people not invited, with the note,
// for the sync to send through the calendar service (Graph's forward). Refused as Respond is.
func (s *Store) QueueForward(ctx context.Context, id model.EventID, to []string, note string, scope model.EditScope) error {
	return s.edit(ctx, id, model.EventEdit{Kind: model.EditForward, To: slices.Clone(to), Comment: model.EditComment(note), Scope: scope})
}

func ptrTo[T any](v T) *T { return &v }

// DeclineByDeleting is delete on an invitation: a decline, with a reply to the organiser.
func (s *Store) DeclineByDeleting(ctx context.Context, id model.EventID, scope model.EditScope) error {
	return s.Respond(ctx, id, model.ResponseDeclined, scope, true, "")
}

// RemoveCancelled queues the delete of an event its organiser called off. ErrReadOnly when it is
// not cancelled, or its calendar is read-only.
func (s *Store) RemoveCancelled(ctx context.Context, id model.EventID) error {
	return s.write(ctx, "remove cancelled", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.isDeleted() {
			return ErrNoSuchEvent
		}
		if !r.hasCalDAV {
			return ErrNoCalDAV
		}
		if !r.readable {
			return ErrUnreadableEvent
		}
		if r.readOnly || !isCancelled(r.series) {
			return ErrReadOnly
		}
		return queueEdit(ctx, tx, r, r.series, model.EventEdit{Kind: model.EditDelete}, true)
	})
}

// isCancelled: the series event is cancelled; with none, every override is.
func isCancelled(s model.EventSeries) bool {
	if s.Base != nil {
		return s.Base.Status == model.StatusCancelled
	}
	return len(s.Overrides) > 0 && !slices.ContainsFunc(s.Overrides, func(o model.EventOverride) bool {
		return o.Details.Status != model.StatusCancelled
	})
}

// MeetingMail is a mail the app sends for a meeting (a reply, a REQUEST or a CANCEL): its draft
// row, its whole message, and its words for search.
type MeetingMail struct {
	Row  model.MessageRow
	Body []byte
	Text string
}

// RespondDone is what the server answered an answer's write. Reply is the reply mail, queued when
// the server gave no Schedule-Tag (with one it answers the organiser itself) and none was queued
// for this answer yet. RepliedByServer: the answer was to go without a response and the server
// sent one anyway.
type RespondDone struct {
	EventDone
	Reply           *MeetingMail
	Counter         *MeetingMail
	RepliedByServer bool
}

// RespondDone: the server took the answer that was done.Revision (as EventChangeDone). In the same
// transaction its reply is kept in the account's Drafts with its body and queued to be sent, once
// per answer however often the done is retried. Without a Drafts folder the change is still done,
// and the answer is kept as one whose reply failed (shown as a failed change) until
// RetryEventReply.
func (s *Store) RespondDone(ctx context.Context, id model.EventID, done RespondDone) error {
	return s.write(ctx, "respond done", func(tx execer) error {
		before, ok, err := changeDone(ctx, tx, id, done.EventDone)
		if err != nil || !ok {
			return err
		}
		index := done.Revision - (before.revision - len(before.pending)) - 1
		var answered *model.EventEdit
		if index >= 0 && index < len(before.pending) && before.pending[index].Kind == model.EditRespond {
			answered = &before.pending[index]
		}
		if done.RepliedByServer && answered != nil {
			if err := markServerReplied(ctx, tx, before.id, answered.Scope); err != nil {
				return err
			}
		}
		if err := queueCounter(ctx, tx, before, done); err != nil {
			return err
		}
		if done.Reply == nil || done.ScheduleTag != "" {
			return nil
		}
		var sentUpTo int
		err = tx.QueryRowContext(ctx, `SELECT reply_sent FROM event WHERE id = ?`, before.id).Scan(&sentUpTo)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && sentUpTo >= done.Revision) {
			return nil
		}
		if err != nil {
			return err
		}
		queued, err := queueDrafts(ctx, tx, before.account, []MeetingMail{*done.Reply})
		if err != nil {
			return err
		}
		if !queued {
			// The answer is on the server; only its mail is owed: kept, to be retried. The answer's
			// scope is the edit's; when the owner gave the change up while it was in flight, the
			// whole event's, as written.
			held := model.EventEdit{Kind: model.EditRespond, SendReply: true}
			if d, ok := lead(done.Series); ok {
				if own, ok := model.OwnAttendee(d, before.own); ok {
					held.Response = own.Response
				}
			}
			if answered != nil {
				held = *answered
			}
			_, err := tx.ExecContext(ctx, `UPDATE event SET failed_reply_json = ?, reply_sent = ? WHERE id = ?`,
				encodeEdits([]model.EventEdit{held}), done.Revision, before.id)
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE event SET reply_sent = ? WHERE id = ?`, done.Revision, before.id)
		return err
	})
}

// queueCounter queues the answer's COUNTER mail, once per answer: it goes by mail whoever sends
// the REPLY (RFC 6638 schedules no COUNTER).
func queueCounter(ctx context.Context, tx execer, before eventRow, done RespondDone) error {
	if done.Counter == nil {
		return nil
	}
	var sentUpTo int
	err := tx.QueryRowContext(ctx, `SELECT counter_sent FROM event WHERE id = ?`, before.id).Scan(&sentUpTo)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && sentUpTo >= done.Revision) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := queueOrOwe(ctx, tx, before.account, []MeetingMail{*done.Counter}); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE event SET counter_sent = ? WHERE id = ?`, done.Revision, before.id)
	return err
}

// queueDrafts keeps each mail in the account's Drafts with its body and queues it to be sent;
// false when there is nothing to queue or no Drafts folder.
func queueDrafts(ctx context.Context, tx execer, account string, mails []MeetingMail) (bool, error) {
	if len(mails) == 0 {
		return false, nil
	}
	drafts, ok, err := draftsFolder(ctx, tx, account)
	if err != nil || !ok {
		return false, err
	}
	for _, mail := range mails {
		draft := mail.Row
		draft.ID, draft.Account, draft.Folder, draft.UID = 0, model.AccountID(account), model.FolderID(drafts), 0
		id, err := storeRow(ctx, tx, draft)
		if err != nil {
			return false, err
		}
		if err := putBody(ctx, tx, id, mail.Body); err != nil {
			return false, err
		}
		text := mail.Text
		if err := reindex(ctx, tx, id, &text); err != nil {
			return false, err
		}
		if err := keepReferences(ctx, tx, id, draft, nil); err != nil {
			return false, err
		}
		from, err := sourceOf(ctx, tx, model.MessageID(id))
		if err != nil {
			return false, err
		}
		if _, err := queue(ctx, tx, model.Action{Kind: model.ActionSend, Message: model.MessageID(id)}, from); err != nil {
			return false, err
		}
	}
	return true, nil
}

// queueOrOwe queues the mails from Drafts when the account has one, else keeps them owed; true when
// queued.
func queueOrOwe(ctx context.Context, tx execer, account string, mails []MeetingMail) (bool, error) {
	queued, err := queueDrafts(ctx, tx, account, mails)
	if err != nil || queued {
		return queued, err
	}
	for _, mail := range mails {
		row, err := json.Marshal(mail.Row)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO meeting_mail_owed (account, row_json, body, text) VALUES (?, ?, ?, ?)`,
			account, string(row), mail.Body, mail.Text); err != nil {
			return false, err
		}
	}
	return false, nil
}

// MeetingChangeDone is EventChangeDone, with the change's mails (the REQUESTs and CANCELs of the
// owner's meeting where the server does not schedule) kept in the account's Drafts and queued, or
// owed while it has none: once per revision, however often the done is retried.
func (s *Store) MeetingChangeDone(ctx context.Context, id model.EventID, done EventDone, mails []MeetingMail) error {
	return s.write(ctx, "meeting change done", func(tx execer) error {
		before, ok, err := changeDone(ctx, tx, id, done)
		if err != nil || !ok || len(mails) == 0 {
			return err
		}
		var sentUpTo int
		err = tx.QueryRowContext(ctx, `SELECT reply_sent FROM event WHERE id = ?`, before.id).Scan(&sentUpTo)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && sentUpTo >= done.Revision) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE event SET reply_sent = ? WHERE id = ?`, done.Revision, before.id); err != nil {
			return err
		}
		_, err = queueOrOwe(ctx, tx, before.account, mails)
		return err
	})
}

// MeetingDeleteDone: the server deleted the owner's meeting. It goes, as DropEventChange drops it,
// and its CANCEL mails are queued (or owed) with it. Nothing when the owner edited it since revision.
func (s *Store) MeetingDeleteDone(ctx context.Context, id model.EventID, revision int, mails []MeetingMail) error {
	return s.write(ctx, "meeting delete done", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if errors.Is(err, ErrNoSuchEvent) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.revision != revision || !r.isDeleted() {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, r.id); err != nil {
			return err
		}
		_, err = queueOrOwe(ctx, tx, r.account, mails)
		return err
	})
}

// QueueOwedMeetingMails queues the mails owed while the account had no Drafts, now that it has one.
func (s *Store) QueueOwedMeetingMails(ctx context.Context, account model.AccountID) error {
	return s.write(ctx, "queue owed meeting mails", func(tx execer) error {
		if _, ok, err := draftsFolder(ctx, tx, string(account)); err != nil || !ok {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, row_json, body, text FROM meeting_mail_owed WHERE account = ? ORDER BY id LIMIT ?`,
			string(account), maxAwaiting)
		if err != nil {
			return err
		}
		var owed []int64
		var mails []MeetingMail
		for rows.Next() {
			var id int64
			var row string
			var m MeetingMail
			if err := rows.Scan(&id, &row, &m.Body, &m.Text); err != nil {
				rows.Close()
				return err
			}
			owed = append(owed, id)
			if json.Unmarshal([]byte(row), &m.Row) == nil {
				mails = append(mails, m)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range owed {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meeting_mail_owed WHERE id = ?`, id); err != nil {
				return err
			}
		}
		_, err = queueDrafts(ctx, tx, string(account), mails)
		return err
	})
}

// GuestAnswer is a guest's answer to the owner's meeting, from their REPLY by mail: who, how, for
// which part, at which SEQUENCE and DTSTAMP (zero when absent).
type GuestAnswer struct {
	Guest    string
	Response model.Response
	Scope    model.EditScope
	Sequence int
	Stamp    time.Time
	// Add: the guest need not be on the meeting yet (someone it was forwarded to); their answer
	// adds them.
	Add bool
}

// TakeGuestAnswer queues a guest's answer as a guestAnswer when the event is the owner's own, the
// scope is the series or one of its occurrences, the guest is listed there, and the answer is not
// older than one taken before or than the meeting held there (RFC 5546 › 2.1.5: a lower SEQUENCE,
// or the same with an earlier DTSTAMP, is stale). A held conflict or failed change stays. False
// when it is not taken.
func (s *Store) TakeGuestAnswer(ctx context.Context, id model.EventID, answer GuestAnswer) (bool, error) {
	guest := strings.ToLower(answer.Guest)
	edit := model.EventEdit{Kind: model.EditGuestAnswer, Email: guest, Response: answer.Response, Scope: answer.Scope}
	taken := false
	err := s.write(ctx, "take guest answer", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.isDeleted() || !r.hasCalDAV || !r.readable || !allows(edit, r.readOnly, r.series, r.own) {
			return nil
		}
		recurrence := answer.Scope.Occurrence
		if recurrence != nil && !isOccurrence(*recurrence, r.series) {
			return nil
		}
		d, ok := lead(r.series)
		if recurrence != nil {
			for _, o := range r.series.Overrides {
				if o.RecurrenceID == *recurrence {
					d, ok = o.Details, true
					break
				}
			}
		}
		listed := slices.ContainsFunc(d.Attendees, func(a model.Attendee) bool { return strings.ToLower(a.Email) == guest })
		if !ok || d.Organizer == "" || !model.IsOrganizer(d, r.own) || (!listed && !answer.Add) || guest == "" ||
			sequenceAt(r.series, recurrence) > answer.Sequence {
			return nil
		}
		edit.Joins = !listed
		key := ""
		if recurrence != nil {
			key = encoded(*recurrence)
		}
		var stamp any
		if !answer.Stamp.IsZero() {
			stamp = answer.Stamp.Unix()
		}
		var heldSequence int
		var heldStamp sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT sequence, stamp FROM guest_answer WHERE event = ? AND guest = ? AND scope = ?`,
			r.id, guest, key).Scan(&heldSequence, &heldStamp)
		switch {
		case err == nil:
			later := !answer.Stamp.IsZero() && (!heldStamp.Valid || answer.Stamp.Unix() > heldStamp.Int64)
			if answer.Sequence < heldSequence || (answer.Sequence == heldSequence && !later) {
				return nil
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO guest_answer (event, guest, scope, sequence, stamp) VALUES (?, ?, ?, ?, ?)`,
			r.id, guest, key, answer.Sequence, stamp); err != nil {
			return err
		}
		taken = true
		return queueEdit(ctx, tx, r, r.series, edit, false)
	})
	return taken, err
}

// isOccurrence is whether t is an occurrence of the series: an override it holds that is not
// cancelled, or one its rule lays out and no EXDATE removes.
func isOccurrence(t model.EventTime, s model.EventSeries) bool {
	if slices.ContainsFunc(s.Overrides, func(o model.EventOverride) bool {
		return o.RecurrenceID == t && o.Details.Status != model.StatusCancelled
	}) {
		return true
	}
	year := t.Wall.Year
	if t.Kind == model.TimeUTC {
		year = time.Unix(t.UTC, 0).UTC().Year()
	}
	if year < 2 || year > 9997 {
		return false
	}
	from := time.Date(year-1, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(year+2, 1, 1, 0, 0, 0, 0, time.UTC)
	return slices.ContainsFunc(model.Occurrences(s, from, to, time.UTC), func(o model.Occurrence) bool {
		return o.RecurrenceID != nil && *o.RecurrenceID == t
	})
}

// sequenceAt is the SEQUENCE the calendar holds for the occurrence (its override's), else for the
// series.
func sequenceAt(s model.EventSeries, recurrence *model.EventTime) int {
	if recurrence != nil {
		for _, o := range s.Overrides {
			if o.RecurrenceID == *recurrence {
				return o.Details.Sequence
			}
		}
	}
	d, _ := lead(s)
	return d.Sequence
}

// ScheduleTag is the last Schedule-Tag the server gave for the event's object; "" for none.
func (s *Store) ScheduleTag(ctx context.Context, id model.EventID) (string, error) {
	var tag sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT schedule_tag FROM event WHERE id = ?`, int64(id)).Scan(&tag)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tag.String, wrap("schedule tag", err)
}

// ResourceName is a calendar object's name in its calendar: the UUID of a urn:uuid: UID, else the
// UID's ASCII letters, digits and hyphens, at most 64; a fresh UUID when none are left.
func ResourceName(uid string) string {
	bare := uid
	if len(uid) >= 9 && strings.EqualFold(uid[:9], "urn:uuid:") {
		bare = uid[9:]
	}
	var b strings.Builder
	for _, r := range bare {
		if b.Len() == 64 {
			break
		}
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return newUID()
	}
	return b.String()
}

// InvitationCopy is the app's own copy of an invitation from mail: the object (ICS), read as
// Series, whose UID it carries, to go into Calendar.
type InvitationCopy struct {
	ICS      []byte
	Series   model.EventSeries
	UID      string
	Calendar model.CalendarID
}

// InsertInvitation puts the app's own copy of an invitation in the calendar, shown at once and
// queued as a create (If-None-Match: *) to the place chosen now. ErrReadOnly when it is not an
// invitation to the account (no own attendee, or the account organises it). An event of the
// account with the same UID is already the invitation's: its id is given, nothing written.
func (s *Store) InsertInvitation(ctx context.Context, c InvitationCopy, w Window) (model.EventID, error) {
	var id int64
	err := s.write(ctx, "insert invitation", func(tx execer) error {
		var account sql.NullString
		var folder string
		var readOnly bool
		err := tx.QueryRowContext(ctx, `SELECT account, href, is_read_only FROM calendar WHERE id = ?`, int64(c.Calendar)).
			Scan(&account, &folder, &readOnly)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !account.Valid) {
			return ErrNoSuchCalendar
		}
		if err != nil {
			return err
		}
		a, ok, err := accountIn(ctx, tx, account.String)
		if err != nil {
			return err
		}
		if !ok || a.CalDAV == "" {
			return ErrNoCalDAV
		}
		if readOnly {
			return ErrReadOnly
		}
		d, ok := lead(c.Series)
		if c.UID != c.Series.UID || !ok {
			return ErrUnreadableEvent
		}
		// Only an invitation to this account goes in as one: not the owner's own, not a forwarded one.
		if !model.IsInvitation(d, a.OwnEmails()) {
			return ErrReadOnly
		}
		if existing, ok, err := liveEvent(ctx, tx, account.String, c.UID); err != nil || ok {
			id = existing
			return err
		}
		if err := w.save(ctx, tx); err != nil {
			return err
		}
		if !strings.HasSuffix(folder, "/") {
			folder += "/"
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO event (account, calendar, uid, series_json, pending_json, revision, new_href, new_ics, origin)
			VALUES (?, ?, ?, '{}', ?, 1, ?, ?, ?)`, account.String, int64(c.Calendar), c.UID,
			encodeEdits([]model.EventEdit{{Kind: model.EditCreate, Details: &d, Rule: c.Series.Rule}}),
			folder+ResourceName(c.UID)+".ics", c.ICS, string(model.OriginApp))
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		if err := saveSeries(ctx, tx, c.Series, id); err != nil {
			return err
		}
		_, err = expand(ctx, tx, id, c.Series, w)
		return err
	})
	return model.EventID(id), err
}

// ApplyInvitationChange shows the organiser's update or cancellation (ics, read as series) at
// once, with the owner's queued answers still on it. An app copy whose create is not on the
// server yet sends the new object in its place. A copy the server has holds it as the object the
// next change from mail is applied to, and the owner's edits are written onto, and queues it as an
// organiserChange, written to the server (RFC 6638 › 3.2.2.2: the client stores what reached it by
// mail) until the server's version has caught up with it. ErrReadOnly for an event that is not an
// invitation.
func (s *Store) ApplyInvitationChange(ctx context.Context, id model.EventID, ics []byte, series model.EventSeries, w Window) error {
	return s.write(ctx, "apply invitation change", func(tx execer) error {
		r, err := fetchEvent(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.isDeleted() {
			return ErrNoSuchEvent
		}
		held, ok := lead(r.series)
		if !r.readable || !ok || !model.IsInvitation(held, r.own) {
			return ErrReadOnly
		}
		if err := w.save(ctx, tx); err != nil {
			return err
		}
		later := slices.Clone(r.pending)
		change := model.EventEdit{Kind: model.EditOrganiserChange}
		next, hasLead := lead(series)
		switch {
		case r.href == "" && len(r.pending) > 0 && r.pending[0].Kind == model.EditCreate && hasLead:
			// The create not sent yet goes as the change; one already on its way lands as it was, and
			// the change, queued after it as its own revision, is written over it then.
			later = later[1:]
			edits := append([]model.EventEdit{{Kind: model.EditCreate, Details: &next, Rule: series.Rule}}, later...)
			edits = append(edits, change)
			if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = ?, pending_json = ?, attempts = 0, revision = revision + 1,
				new_ics = CASE WHEN new_href IS NULL THEN NULL ELSE ? END WHERE id = ?`, ics, encodeEdits(edits), ics, r.id); err != nil {
				return err
			}
		case r.href != "" && r.hasCalDAV && !r.readOnly:
			// Each change from mail is its own revision: one written while the next came stays queued
			// after it.
			later = append(later, change)
			if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = ?, pending_json = ?, attempts = 0, revision = revision + 1
				WHERE id = ?`, ics, encodeEdits(later), r.id); err != nil {
				return err
			}
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE event SET applied_ics = ? WHERE id = ?`, ics, r.id); err != nil {
				return err
			}
		}
		shown := onTop(series, later, r.own)
		if err := saveSeries(ctx, tx, shown, r.id); err != nil {
			return err
		}
		_, err = expand(ctx, tx, r.id, shown, w)
		return err
	})
}

// InvitationRecord is what a message's invitation was and did, kept once per message. Reply is,
// for a REPLY, who answered and how. AwaitingCalendar: not applied because the account has no
// calendar to put it in yet; taken again. IsUpdate: a later version of a meeting the calendar
// held; TimeMoved, for one the engine applied, whether its time moved (nil when unknown). Title is
// the meeting's SUMMARY, for a card whose event is gone.
type InvitationRecord struct {
	Message          model.MessageID
	Method           model.InvitationMethod
	UID              string
	RecurrenceID     *model.EventTime
	Sequence         int
	Event            model.EventID
	Applied          bool
	Reply            *model.InvitationReply
	AwaitingCalendar bool
	IsUpdate         bool
	TimeMoved        *bool
	Title            string
	// ForwardedBy is, for a REQUEST one of the meeting's guests passed on, that guest's address.
	ForwardedBy string
}

var responseNames = map[model.Response]string{
	model.ResponseNeedsAction: "NEEDS-ACTION", model.ResponseAccepted: "ACCEPTED", model.ResponseTentative: "TENTATIVE",
	model.ResponseDeclined: "DECLINED", model.ResponseDelegated: "DELEGATED",
}

// RecordInvitation remembers what a message's invitation was and did.
func (s *Store) RecordInvitation(ctx context.Context, rec InvitationRecord) error {
	return s.write(ctx, "record invitation", func(tx execer) error {
		if err := requireMessage(ctx, tx, rec.Message); err != nil {
			return err
		}
		var recurrence, replyEmail, replyResponse, timeMoved, title, forwardedBy any
		if rec.RecurrenceID != nil {
			recurrence = encoded(*rec.RecurrenceID)
		}
		if rec.Reply != nil {
			replyEmail, replyResponse = rec.Reply.Email, responseNames[rec.Reply.Response]
		}
		if rec.TimeMoved != nil {
			timeMoved = *rec.TimeMoved
		}
		if rec.ForwardedBy != "" {
			forwardedBy = rec.ForwardedBy
		}
		if rec.Title != "" {
			title = string([]rune(rec.Title)[:min(len([]rune(rec.Title)), maxTitle)])
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO invitation_message (message, method, uid, recurrence_id_json, sequence,
			event, applied, reply_email, reply_response, awaiting_calendar, is_update, time_moved, title, forwarded_by)
			VALUES (?, ?, ?, ?, ?, (SELECT id FROM event WHERE id = ?), ?, ?, ?, ?, ?, ?, ?, ?)`,
			int64(rec.Message), string(rec.Method), rec.UID, recurrence, rec.Sequence, int64(rec.Event), rec.Applied, replyEmail,
			replyResponse, rec.AwaitingCalendar, rec.IsUpdate || rec.TimeMoved != nil, timeMoved, title, forwardedBy)
		return err
	})
}

// Invitation is what the message's invitation is, and the event it is about (the event it changed,
// else by account and UID); false for a message not read as an invitation.
func (s *Store) Invitation(ctx context.Context, message model.MessageID) (model.InvitationState, bool, error) {
	var state model.InvitationState
	found := false
	err := s.read(ctx, "invitation", func(tx execer) error {
		var (
			method, uid, account                         string
			recurrence, replyEmail, replyResponse, title sql.NullString
			forwardedBy                                  sql.NullString
			event, timeMoved                             sql.NullInt64
			applied, isUpdate, awaiting                  bool
		)
		err := tx.QueryRowContext(ctx, `SELECT i.method, i.uid, i.recurrence_id_json, i.sequence, i.event, i.applied, i.reply_email,
			i.reply_response, i.is_update, i.time_moved, i.title, i.awaiting_calendar, i.forwarded_by, m.account
			FROM invitation_message i JOIN message m ON m.id = i.message WHERE i.message = ?`, int64(message)).
			Scan(&method, &uid, &recurrence, &state.Sequence, &event, &applied, &replyEmail, &replyResponse, &isUpdate, &timeMoved, &title,
				&awaiting, &forwardedBy, &account)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch state.Method = model.InvitationMethod(method); state.Method {
		case model.MethodRequest, model.MethodAdd, model.MethodCancel, model.MethodReply, model.MethodCounter, model.MethodDeclineCounter:
		default:
			return nil
		}
		if recurrence.Valid {
			if t, ok := decoded[model.EventTime](recurrence); ok {
				state.RecurrenceID = &t
			}
		}
		var e model.CalendarEvent
		var ok bool
		for _, try := range []struct {
			clause string
			args   []any
			skip   bool
		}{
			{"o.event = ?", []any{event.Int64}, !event.Valid},
			{ownByUID, []any{account, uid}, false},
		} {
			if try.skip || ok {
				continue
			}
			if e, ok, err = findEvent(ctx, tx, try.clause, try.args, state.RecurrenceID); err != nil {
				return err
			}
			if !ok {
				if e, ok, err = findEvent(ctx, tx, try.clause, try.args, nil); err != nil {
					return err
				}
			}
		}
		if ok {
			state.Event = &e
		}
		isRequest := state.Method == model.MethodRequest || state.Method == model.MethodAdd
		state.WaitsForCalendar = awaiting && !ok && isRequest
		state.IsUpdate = isUpdate
		if !isUpdate && isRequest {
			if state.IsUpdate, err = hadEarlierVersion(ctx, tx, account, uid, state.Sequence); err != nil {
				return err
			}
		}
		if state.Method != model.MethodReply {
			if state.IsOutdated, err = isOutdated(ctx, tx, account, uid, state.Sequence, recurrence, state.Event, state.RecurrenceID); err != nil {
				return err
			}
		}
		state.WasApplied = applied
		if replyEmail.Valid {
			for r, name := range responseNames {
				if name == replyResponse.String {
					state.Reply = &model.InvitationReply{Email: replyEmail.String, Response: r}
				}
			}
		}
		if timeMoved.Valid {
			state.TimeMoved = ptrTo(timeMoved.Int64 != 0)
		}
		state.Title = title.String
		if isRequest {
			state.ForwardedBy = forwardedBy.String
		}
		found = true
		return nil
	})
	return state, found, err
}

// hadEarlierVersion: the account had an earlier version of the meeting by mail (a REQUEST or ADD
// with a lower SEQUENCE that was applied; a spoofed or refused one never counts).
func hadEarlierVersion(ctx context.Context, tx execer, account, uid string, sequence int) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invitation_message i JOIN message m ON m.id = i.message
		WHERE m.account = ? AND i.uid = ? AND i.method IN ('REQUEST', 'ADD') AND i.applied = 1 AND i.sequence < ?`,
		account, uid, sequence).Scan(&n)
	return n > 0, err
}

// isOutdated: a newer SEQUENCE for the message's occurrence is applied already, by a later message
// of the account or in the event the calendar holds.
func isOutdated(ctx context.Context, tx execer, account, uid string, sequence int, recurrenceJSON sql.NullString,
	event *model.CalendarEvent, recurrence *model.EventTime) (bool, error) {
	var newer int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invitation_message i JOIN message m ON m.id = i.message
		WHERE m.account = ? AND i.uid = ? AND i.applied = 1 AND i.method != 'REPLY' AND i.sequence > ?
			AND IFNULL(i.recurrence_id_json, '') = IFNULL(?, '')`, account, uid, sequence, recurrenceJSON).Scan(&newer); err != nil {
		return false, err
	}
	if newer > 0 || event == nil {
		return newer > 0, nil
	}
	var text sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT series_json FROM event WHERE id = ?`, int64(event.ID)).Scan(&text); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	held, ok := decodeSeries(text)
	return ok && sequenceAt(held, recurrence) > sequence, nil
}

// mergeAppCopies: the server's object id and an app copy of the same invitation (same account and
// UID, another address) are one invitation. The server's is kept, the app's own answer and reminder
// are queued on it while the server's still says NEEDS-ACTION, and the app copy becomes a queued
// delete of its address. An app create that landed at the server's address is that object: it is
// dropped without a request.
func mergeAppCopies(ctx context.Context, tx execer, id int64) error {
	server, err := fetchEvent(ctx, tx, model.EventID(id))
	if err != nil || !server.readable || server.href == "" || server.readOnly {
		// A copy in a read-only calendar is someone else's: nothing can be answered on it.
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM event WHERE account = ? AND uid = ? AND id != ? AND origin = ? LIMIT ?`,
		server.account, server.series.UID, id, string(model.OriginApp), maxFindRows)
	if err != nil {
		return err
	}
	var copies []int64
	for rows.Next() {
		var c int64
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return err
		}
		copies = append(copies, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range copies {
		app, err := fetchEvent(ctx, tx, model.EventID(c))
		if err != nil {
			return err
		}
		if app.isDeleted() || app.href == server.href {
			continue
		}
		if err := carryOver(ctx, tx, app, id, server.series); err != nil {
			return err
		}
		if app.href == "" && app.newHref == server.href {
			if _, err := tx.ExecContext(ctx, `DELETE FROM event WHERE id = ?`, c); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE event SET origin = ? WHERE id = ?`, string(model.OriginApp), id); err != nil {
				return err
			}
			continue
		}
		series := app.series
		if !app.readable {
			series = server.series
		}
		if err := queueEdit(ctx, tx, app, series, model.EventEdit{Kind: model.EditDelete}, true); err != nil {
			return err
		}
	}
	return nil
}

// carryOver queues the app copy's answer and reminder on the server's copy: while the server's
// copy says NEEDS-ACTION, or, once the app has mailed its REPLY and owes none, when the server's
// copy says another answer than that one (the server answers the organiser for what it is
// written, and the organiser has this answer already).
func carryOver(ctx context.Context, tx execer, app eventRow, id int64, held model.EventSeries) error {
	mine, ok1 := lead(app.series)
	theirs, ok2 := lead(held)
	theirOwn, ok3 := model.OwnAttendee(theirs, app.own)
	if !app.readable || !ok1 || !ok2 || !ok3 {
		return nil
	}
	sendReply := false
	for i := len(app.pending) - 1; i >= 0; i-- {
		if app.pending[i].Kind == model.EditRespond {
			sendReply = app.pending[i].SendReply
			break
		}
	}
	mailed := false
	if !sendReply {
		var sent int
		if err := tx.QueryRowContext(ctx, `SELECT reply_sent FROM event WHERE id = ?`, app.id).Scan(&sent); err != nil {
			return err
		}
		mailed = sent > 0
	}
	if !mailed && theirOwn.Response != model.ResponseNeedsAction {
		return nil
	}
	var edits []model.EventEdit
	if own, ok := model.OwnAttendee(mine, app.own); ok && own.Response != model.ResponseNeedsAction && own.Response != theirOwn.Response {
		edits = append(edits, model.EventEdit{Kind: model.EditRespond, Response: own.Response, SendReply: sendReply})
	}
	if (mine.Reminder == nil) != (theirs.Reminder == nil) || (mine.Reminder != nil && *mine.Reminder != *theirs.Reminder) {
		edits = append(edits, model.EventEdit{Kind: model.EditOwnReminder, Reminder: mine.Reminder})
	}
	for _, e := range edits {
		current, err := fetchEvent(ctx, tx, model.EventID(id))
		if err != nil {
			return err
		}
		if !current.readable {
			return nil
		}
		if err := queueEdit(ctx, tx, current, current.series, e, true); err != nil {
			return err
		}
	}
	return nil
}
