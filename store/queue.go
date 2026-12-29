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

	"github.com/outwright/outwright-engine/model"
)

// maxSubmitted is the most addresses a draft is kept as already taken for.
const maxSubmitted = 10_000

// maxKeptDrafts is the most Graph drafts a send notes as there before its first try.
const maxKeptDrafts = 1_000

// PendingAction is a change waiting for the server, with where its message stood when it was made.
type PendingAction struct {
	ID      int64
	Action  model.Action
	Account model.AccountID
	// SourceFolder and SourceUID are where the message was; SourceUID is 0 when it was not
	// numbered, or the folder was renumbered since and it must be found again by Message-ID.
	SourceFolder model.FolderID
	SourceUID    uint32
	// SourceGraph is the message's Graph id (or, over JMAP, its Email id) when the change was
	// made; "" for none.
	SourceGraph string
	// SourceMessageID is the message's Message-ID as its row held it when the change was queued, "" for none:
	// what finds it on the server once its row went here, whatever protocol numbers it then.
	SourceMessageID string
	// Attempts counts the runs that failed it; Code is the last failure's.
	Attempts int
	Code     string
	// QueuedAt is when it was queued; zero for one queued before that was kept.
	QueuedAt time.Time
	// AnswerLost is when a try's answer was last lost (it may have reached the server); zero
	// when none was. LostDraft is the Graph draft that try was sending, "" for none.
	AnswerLost time.Time
	LostDraft  string
	// LostMailSend is whether that try was the message's own send (sendMail, no draft): it is
	// never sent again, only looked for.
	LostMailSend bool
	// LostSince is when a try's answer was first lost; zero when none was.
	LostSince time.Time
	// KeptDrafts are the Graph drafts with the message's Message-ID that were there before the
	// send's first try made one of its own; nil when they were not noted.
	KeptDrafts []string
}

func encodeAction(a model.Action) (string, error) {
	b, err := json.Marshal(a)
	return string(b), err
}

// source is where a message stands.
type source struct {
	account string
	folder  int64
	uid     int64
	kind    model.FolderKind
	// graph is the message's Graph id, kept with a change whose message's row goes (a delete for
	// good, a sent draft); unset for every other.
	graph sql.NullString
	// messageID is the message's Message-ID header, "" for none.
	messageID string
}

// withGraphID is from with the message's Graph id, or its Email id over JMAP, when it has one.
func withGraphID(ctx context.Context, tx execer, id model.MessageID, from source) (source, error) {
	err := tx.QueryRowContext(ctx, `SELECT graph_id FROM graph_message WHERE message = ?
		UNION ALL SELECT jmap_id FROM jmap_message WHERE message = ? LIMIT 1`, int64(id), int64(id)).Scan(&from.graph)
	if errors.Is(err, sql.ErrNoRows) {
		return from, nil
	}
	return from, err
}

func sourceOf(ctx context.Context, tx execer, id model.MessageID) (source, error) {
	var s source
	var kind string
	err := tx.QueryRowContext(ctx, `SELECT m.account, m.folder, m.uid, f.kind, COALESCE(m.message_id_header, '') FROM message m
		JOIN folder f ON f.id = m.folder WHERE m.id = ?`, int64(id)).Scan(&s.account, &s.folder, &s.uid, &kind, &s.messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return source{}, ErrNoSuchMessage
	}
	s.kind = model.FolderKind(kind)
	return s, err
}

// Enqueue makes the change here and queues it for the server, with the message's folder and uid
// as they were, in one transaction, and returns its place in the queue. A move gives the message
// uid 0 until SettleMove. A change with nothing to do (a move to the folder the message is in)
// is not queued, and its id is 0.
func (s *Store) Enqueue(ctx context.Context, a model.Action) (int64, error) {
	ids, err := s.EnqueueAll(ctx, []model.Action{a})
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// EnqueueAll is Enqueue of several changes in one transaction (Mark all read): all of them are
// made and queued, or none. Their moves are made together (laterMoves).
func (s *Store) EnqueueAll(ctx context.Context, actions []model.Action) ([]int64, error) {
	for _, a := range actions {
		if err := a.Validate(); err != nil {
			return nil, err
		}
	}
	ids := make([]int64, len(actions))
	err := s.write(ctx, "enqueue", func(tx execer) error {
		later := &laterMoves{}
		for i, a := range actions {
			if later.holds(a.Message) {
				if err := later.make(ctx, tx); err != nil {
					return err
				}
			}
			var err error
			if ids[i], err = enqueueWith(ctx, tx, a, later); err != nil {
				return err
			}
		}
		return later.make(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// EnqueueGroups is Enqueue of many changes in groups (inGroups), each group one transaction: the
// rest of a change to many messages, after the page the owner sees. A change whose message is
// gone meanwhile is passed over (0), the others in its group made all the same. landed, when not
// nil, is told of each group's changes (from, to) once they are made.
func (s *Store) EnqueueGroups(ctx context.Context, actions []model.Action, landed func(from, to int)) ([]int64, error) {
	for _, a := range actions {
		if err := a.Validate(); err != nil {
			return nil, err
		}
	}
	ids := make([]int64, len(actions))
	err := s.inGroupsThen(ctx, "enqueue", len(actions), func(tx execer, from, to int) error {
		for i := from; i < to; i++ {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT one`); err != nil {
				return err
			}
			id, err := enqueue(ctx, tx, actions[i])
			if errors.Is(err, ErrNoSuchMessage) {
				if _, err := tx.ExecContext(ctx, `ROLLBACK TO one`); err != nil {
					return err
				}
				id, err = 0, nil
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `RELEASE one`); err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	}, landed)
	return ids, err
}

// PlacesOf is where each of the messages held is; a message not held is left out.
func (s *Store) PlacesOf(ctx context.Context, ids []model.MessageID) (map[model.MessageID]Placed, error) {
	held, err := placedWhere(ctx, s.readDB(ctx), `SELECT id, account, folder FROM message WHERE id IN (SELECT value FROM json_each(?))`, jsonOf(ids))
	if err != nil {
		return nil, wrap("places", err)
	}
	out := make(map[model.MessageID]Placed, len(held))
	for _, p := range held {
		out[p.ID] = p
	}
	return out, nil
}

// enqueue is Enqueue in tx. A draft already queued to be sent, on its own row or on another row
// of the same Graph message, is not queued again (0): one confirmed send goes once.
func enqueue(ctx context.Context, tx execer, a model.Action) (int64, error) {
	return enqueueWith(ctx, tx, a, nil)
}

// enqueueWith is enqueue with the message's move left to later when later is not nil.
func enqueueWith(ctx context.Context, tx execer, a model.Action, later *laterMoves) (int64, error) {
	from, err := sourceOf(ctx, tx, a.Message)
	if err != nil {
		return 0, err
	}
	if a.Kind == model.ActionSend {
		rows, err := sameGraphRows(ctx, tx, a.Message)
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			sends, err := queuedSends(ctx, tx, from.account, row)
			if err != nil || len(sends) > 0 {
				return 0, err
			}
		}
	}
	if a.Kind == model.ActionDelete && from.kind == model.FolderTrash {
		if from, err = withGraphID(ctx, tx, a.Message, from); err != nil {
			return 0, err
		}
	}
	if a, err = withReport(ctx, tx, a, from); err != nil {
		return 0, err
	}
	did, err := perform(ctx, tx, a, from, later)
	// A report on a mail already where it would go is still told; nothing changes here.
	if err != nil || (!did && a.Report == "") {
		return 0, err
	}
	if err := markReported(ctx, tx, a); err != nil {
		return 0, err
	}
	return queue(ctx, tx, a, from)
}

// markReported marks the message phishing at once for a phishing report and clears the mark for
// not junk, as the server's $Phishing will say; a Microsoft message (mapped to Graph, or of an
// account whose mail comes over Graph) has no such mark, so it is left alone.
func markReported(ctx context.Context, tx execer, a model.Action) error {
	var on bool
	switch a.Report {
	case model.ReportPhishing:
		on = true
	case model.ReportNotJunk:
	default:
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET is_phishing = ? WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM graph_message WHERE message = ?)
		AND NOT EXISTS (SELECT 1 FROM account a WHERE a.id = message.account
			AND json_extract(a.data, '$.mailVia') = ?)`, on, int64(a.Message), int64(a.Message), string(model.MailViaGraph))
	return err
}

// withReport is a's report: one given is kept; otherwise a move into Junk reports junk, and one
// out of Junk to anywhere but the Trash reports not junk.
func withReport(ctx context.Context, tx execer, a model.Action, from source) (model.Action, error) {
	if a.Report != "" || (a.Kind != model.ActionMove && a.Kind != model.ActionMoveTo) {
		return a, nil
	}
	to := a.ToKind
	if a.Kind == model.ActionMoveTo {
		var kind string
		err := tx.QueryRowContext(ctx, `SELECT kind FROM folder WHERE id = ? AND account = ?`, int64(a.ToFolder), from.account).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			return a, nil // perform refuses it
		}
		if err != nil {
			return a, err
		}
		to = model.FolderKind(kind)
	}
	switch {
	case to == model.FolderJunk && from.kind != model.FolderJunk:
		a.Report = model.ReportJunk
	case from.kind == model.FolderJunk && to != model.FolderJunk && to != model.FolderTrash:
		a.Report = model.ReportNotJunk
	}
	return a, nil
}

// sameGraphRows is the message and every row of the account's that holds its Graph id.
func sameGraphRows(ctx context.Context, tx execer, message model.MessageID) ([]model.MessageID, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.message FROM graph_message g
		JOIN folder gf ON gf.id = g.folder
		JOIN graph_message o ON o.graph_id = g.graph_id AND o.message != g.message
		JOIN folder ofo ON ofo.id = o.folder AND ofo.account = gf.account
		WHERE g.message = ?`, int64(message))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.MessageID{message}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, model.MessageID(id))
	}
	return out, rows.Err()
}

func queue(ctx context.Context, tx execer, a model.Action, from source) (int64, error) {
	data, err := encodeAction(a)
	if err != nil {
		return 0, err
	}
	// Only the columns a change has a value for are named.
	columns, values := "account, action, source_folder, source_uid, queued_at", "?, ?, ?, ?, ?"
	args := []any{from.account, data, from.folder, from.uid, time.Now().UnixNano()}
	if from.graph.Valid {
		columns, values, args = columns+", source_graph", values+", ?", append(args, from.graph)
	}
	if from.messageID != "" {
		columns, values, args = columns+", source_message_id", values+", ?", append(args, from.messageID)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO pending_action (`+columns+`) VALUES (`+values+`)`, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// perform is the change's effect here; false when there was nothing to do. A move is left to later
// when later is not nil.
func perform(ctx context.Context, tx execer, a model.Action, from source, later *laterMoves) (bool, error) {
	id := int64(a.Message)
	switch a.Kind {
	case model.ActionSetRead:
		_, err := tx.ExecContext(ctx, `UPDATE message SET is_read = ? WHERE id = ?`, a.On, id)
		return err == nil, err
	case model.ActionSetFlagged:
		_, err := tx.ExecContext(ctx, `UPDATE message SET is_flagged = ? WHERE id = ?`, a.On, id)
		return err == nil, err
	case model.ActionMove:
		to, err := folderOfKind(ctx, tx, from.account, a.ToKind)
		if err != nil {
			return false, err
		}
		return move(ctx, tx, id, to, from, later)
	case model.ActionMoveTo:
		var to int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE id = ? AND account = ?`, int64(a.ToFolder), from.account).Scan(&to)
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNoSuchFolder
		}
		if err != nil {
			return false, err
		}
		return move(ctx, tx, id, to, from, later)
	case model.ActionDelete:
		// A draft deleted is not sent: its queued send is taken back.
		sends, err := queuedSends(ctx, tx, from.account, a.Message)
		if err != nil {
			return false, err
		}
		for _, send := range sends {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, send); err != nil {
				return false, err
			}
		}
		if from.kind != model.FolderTrash {
			to, err := folderOfKind(ctx, tx, from.account, model.FolderTrash)
			if err != nil {
				return false, err
			}
			return move(ctx, tx, id, to, from, later)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM message WHERE id = ?`, id)
		return err == nil, err
	case model.ActionSend, model.ActionSaveDraft:
		// The owner tries again: a refusal before no longer stands.
		_, err := tx.ExecContext(ctx, `UPDATE message SET not_sent = NULL WHERE id = ?`, id)
		return err == nil, err
	}
	return true, nil // fileSent: nothing here
}

func folderOfKind(ctx context.Context, tx execer, account string, kind model.FolderKind) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM folder WHERE kind = ? AND account = ? ORDER BY id LIMIT 1`, string(kind), account).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoSuchFolder
	}
	return id, err
}

func move(ctx context.Context, tx execer, id, to int64, from source, later *laterMoves) (bool, error) {
	if to == from.folder {
		return false, nil
	}
	if later != nil {
		later.add(id, to, from)
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ?, uid = 0 WHERE id = ?`, to, id); err != nil {
		return false, err
	}
	return true, retakeLeavingJunk(ctx, tx, id, to, from)
}

// laterMoves are the moves of a change to many messages, made together in one statement: a write
// to message runs every trigger on it in the statement, and SQLite keeps a statement's pages as
// they were (its statement journal) for each statement, so 500 messages deleted one statement each
// wrote those pages 500 times over. They are made before an action that comes to a message one of
// them moves, and at the change's end; nothing else of the change reads where a message is.
type laterMoves struct {
	moves []laterMove
	ids   map[int64]bool
}

type laterMove struct {
	id, to int64
	from   source
}

func (l *laterMoves) holds(id model.MessageID) bool { return l.ids[int64(id)] }

func (l *laterMoves) add(id, to int64, from source) {
	if l.ids == nil {
		l.ids = map[int64]bool{}
	}
	l.moves = append(l.moves, laterMove{id: id, to: to, from: from})
	l.ids[id] = true
}

// make makes the moves held and forgets them.
func (l *laterMoves) make(ctx context.Context, tx execer) error {
	if len(l.moves) == 0 {
		return nil
	}
	pairs := make([][2]int64, len(l.moves))
	for i, m := range l.moves {
		pairs[i] = [2]int64{m.id, m.to}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = t.folder, uid = 0
		FROM (SELECT json_extract(value, '$[0]') AS id, json_extract(value, '$[1]') AS folder FROM json_each(?)) AS t
		WHERE message.id = t.id`, jsonOf(pairs)); err != nil {
		return err
	}
	for _, m := range l.moves {
		if err := retakeLeavingJunk(ctx, tx, m.id, m.to, m.from); err != nil {
			return err
		}
	}
	l.moves, l.ids = l.moves[:0], nil
	return nil
}

// Pending is the account's queued changes, oldest first. It only reads, beside whatever write holds
// the gate, so asking what is waiting is never held up; a stored change that cannot be read is
// then removed in a write of its own, as it would otherwise stand in the queue for ever.
func (s *Store) Pending(ctx context.Context, account model.AccountID, limit int) ([]PendingAction, error) {
	var out []PendingAction
	var broken []int64
	err := s.read(ctx, "pending", func(tx execer) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, action, source_folder, source_uid, source_graph, attempts, code, answer_lost_at, lost_draft,
			lost_since, kept_drafts, lost_mail_send, COALESCE(source_message_id, ''), queued_at FROM pending_action WHERE account = ? ORDER BY id LIMIT ?`, string(account), clampLimit(limit, maxRows))
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				p      PendingAction
				data   string
				folder sql.NullInt64
				uid    int64
				graph  sql.NullString
				lost   sql.NullInt64
				draft  sql.NullString
				since  sql.NullInt64
				kept   sql.NullString
				queued int64
			)
			if err := rows.Scan(&p.ID, &data, &folder, &uid, &graph, &p.Attempts, &p.Code, &lost, &draft, &since, &kept,
				&p.LostMailSend, &p.SourceMessageID, &queued); err != nil {
				rows.Close()
				return err
			}
			a, err := model.DecodeAction([]byte(data))
			if err != nil {
				broken = append(broken, p.ID)
				continue
			}
			p.Action, p.Account, p.SourceFolder, p.SourceUID = a, account, model.FolderID(folder.Int64), uint32Of(uid)
			p.SourceGraph, p.AnswerLost, p.LostDraft = graph.String, lostAt(lost), draft.String
			p.LostSince, p.KeptDrafts, p.QueuedAt = lostAt(since), keptDrafts(kept), queuedAt(queued)
			out = append(out, p)
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil || len(broken) == 0 {
		return out, err
	}
	err = s.write(ctx, "pending", func(tx execer) error {
		for _, id := range broken {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// PendingAction is one queued change by its id, with its account; ErrNoSuchAction when no change
// has it (done, or never queued).
func (s *Store) PendingAction(ctx context.Context, id int64) (PendingAction, error) {
	var (
		p       PendingAction
		data    string
		account string
		folder  sql.NullInt64
		uid     int64
		graph   sql.NullString
		lost    sql.NullInt64
		draft   sql.NullString
		since   sql.NullInt64
		kept    sql.NullString
		queued  int64
	)
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT id, account, action, source_folder, source_uid, source_graph, attempts, code,
		answer_lost_at, lost_draft, lost_since, kept_drafts, lost_mail_send, COALESCE(source_message_id, ''), queued_at
		FROM pending_action WHERE id = ?`, id).
		Scan(&p.ID, &account, &data, &folder, &uid, &graph, &p.Attempts, &p.Code, &lost, &draft, &since, &kept, &p.LostMailSend,
			&p.SourceMessageID, &queued)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingAction{}, ErrNoSuchAction
	}
	if err != nil {
		return PendingAction{}, wrap("pending action", err)
	}
	a, err := model.DecodeAction([]byte(data))
	if err != nil {
		return PendingAction{}, ErrNoSuchAction
	}
	p.Action, p.Account, p.SourceFolder, p.SourceUID = a, model.AccountID(account), model.FolderID(folder.Int64), uint32Of(uid)
	p.SourceGraph, p.AnswerLost, p.LostDraft = graph.String, lostAt(lost), draft.String
	p.LostSince, p.KeptDrafts, p.QueuedAt = lostAt(since), keptDrafts(kept), queuedAt(queued)
	return p, nil
}

// queuedAt is a change's queued_at as a time; zero for none kept.
func queuedAt(at int64) time.Time {
	if at <= 0 {
		return time.Time{}
	}
	return time.Unix(0, at).UTC()
}

func lostAt(at sql.NullInt64) time.Time {
	if !at.Valid {
		return time.Time{}
	}
	return time.Unix(0, at.Int64).UTC()
}

// keptDrafts is a change's noted drafts; nil when none were noted.
func keptDrafts(kept sql.NullString) []string {
	if !kept.Valid {
		return nil
	}
	out := []string{}
	if json.Unmarshal([]byte(kept.String), &out) != nil {
		return nil
	}
	return out
}

// NoteAnswerLost records that a try of the change lost its answer at at, sending the Graph draft
// draft ("" for none), or the message itself when mailSend: what it asked for may have been done.
// The first loss's time is kept too; one after at (the clock set back) starts again at at.
func (s *Store) NoteAnswerLost(ctx context.Context, id int64, at time.Time, draft string, mailSend bool) error {
	var kept any
	if draft != "" {
		kept = draft
	}
	res, err := s.exec(ctx, `UPDATE pending_action SET answer_lost_at = ?, lost_draft = ?, lost_mail_send = ?,
		lost_since = MIN(COALESCE(lost_since, ?), ?) WHERE id = ?`,
		at.UnixNano(), kept, mailSend, at.UnixNano(), at.UnixNano(), id)
	return changed(res, wrap("note answer lost", err), ErrNoSuchAction)
}

// NoteKeptDrafts records the Graph drafts with a send's Message-ID that were there before its
// first try made one: they are never taken for what a try left behind. Only the first note
// stands: a later one would take what an earlier try left for the owner's. Past maxKeptDrafts
// none are noted, and nothing is taken for a leftover.
func (s *Store) NoteKeptDrafts(ctx context.Context, id int64, drafts []string) error {
	if drafts == nil {
		drafts = []string{}
	}
	kept := "null" // noted, but too many to know
	if len(drafts) <= maxKeptDrafts {
		data, err := json.Marshal(drafts)
		if err != nil {
			return wrap("note kept drafts", err)
		}
		kept = string(data)
	}
	res, err := s.exec(ctx, `UPDATE pending_action SET kept_drafts = COALESCE(kept_drafts, ?) WHERE id = ?`, kept, id)
	return changed(res, wrap("note kept drafts", err), ErrNoSuchAction)
}

// ForgetFailures clears a change's failed tries: it is tried again as if new.
func (s *Store) ForgetFailures(ctx context.Context, id int64) error {
	res, err := s.exec(ctx, `UPDATE pending_action SET attempts = 0, code = '', tried_at = NULL WHERE id = ?`, id)
	return changed(res, wrap("forget failures", err), ErrNoSuchAction)
}

// WaitsForServer is whether a change to the message waits in the queue for the server.
func (s *Store) WaitsForServer(ctx context.Context, message model.MessageID) (bool, error) {
	var waits bool
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pending_action
		WHERE json_extract(action, '$.message') = ?)`, int64(message)).Scan(&waits)
	return waits, wrap("waits for server", err)
}

// PendingCount is how many of the account's changes wait to reach the server.
func (s *Store) PendingCount(ctx context.Context, account model.AccountID) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM pending_action WHERE account = ?`, string(account)).Scan(&n)
	if err != nil {
		return 0, wrap("pending count", err)
	}
	return n, nil
}

// Complete takes a change that is done with out of the queue.
func (s *Store) Complete(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM pending_action WHERE id = ?`, id)
	return wrap("complete", err)
}

// Fail records a failed try of a change by its code and returns how many tries have failed. The
// change stays in the queue, tried again on the next run (a send failed for good is RefuseSend).
func (s *Store) Fail(ctx context.Context, id int64, code string) (int, error) {
	var attempts int
	err := s.write(ctx, "fail", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE pending_action SET attempts = attempts + 1, code = ? WHERE id = ?`, code, id)
		if err := changed(res, err, ErrNoSuchAction); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT attempts FROM pending_action WHERE id = ?`, id).Scan(&attempts)
	})
	return attempts, err
}

// NoteSpacedTry is Fail with the try counted at most once per gap (and when the clock went back):
// however often the queue runs, a change the server keeps refusing is given up only after its
// tries' time. It answers the attempts.
func (s *Store) NoteSpacedTry(ctx context.Context, id int64, now time.Time, gap time.Duration, code string) (int, error) {
	var attempts int
	err := s.write(ctx, "note spaced try", func(tx execer) error {
		at, apart := now.Unix(), int64(gap/time.Second)
		if _, err := tx.ExecContext(ctx, `UPDATE pending_action SET attempts = attempts + 1, tried_at = ?, code = ?
			WHERE id = ? AND (tried_at IS NULL OR ? - tried_at >= ? OR ? < tried_at)`, at, code, id, at, apart, at); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT attempts FROM pending_action WHERE id = ?`, id).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAction
		}
		return err
	})
	return attempts, err
}

// NoteDeferredSend is Fail for a send its server deferred (an SMTP 4xx), its deferral counted at
// most once per gap (and when the clock went back) apart from its other failures: however often the
// queue runs, a send the server keeps deferring is given up only after its tries' time, and a
// network down meanwhile never counts. It answers the deferrals counted.
func (s *Store) NoteDeferredSend(ctx context.Context, id int64, now time.Time, gap time.Duration, code string) (int, error) {
	var deferrals int
	err := s.write(ctx, "note deferred send", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE pending_action SET attempts = attempts + 1, code = ? WHERE id = ?`, code, id)
		if err := changed(res, err, ErrNoSuchAction); err != nil {
			return err
		}
		at, apart := now.Unix(), int64(gap/time.Second)
		if _, err := tx.ExecContext(ctx, `INSERT INTO send_deferral (action, deferrals, counted_at) VALUES (?, 1, ?)
			ON CONFLICT (action) DO UPDATE SET deferrals = deferrals + 1, counted_at = excluded.counted_at
			WHERE ? - counted_at >= ? OR ? < counted_at`, id, at, at, apart, at); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT deferrals FROM send_deferral WHERE action = ?`, id).Scan(&deferrals)
	})
	return deferrals, err
}

// SendDeferredAt is when the send's last deferral was counted (NoteDeferredSend), and whether it
// was ever deferred.
func (s *Store) SendDeferredAt(ctx context.Context, id int64) (time.Time, bool, error) {
	var at int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT counted_at FROM send_deferral WHERE action = ?`, id).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, wrap("send deferred at", err)
	}
	return time.Unix(at, 0), true, nil
}

// ReleaseHeld lets the account's held sends (every account's for "") go at once: their hold is
// cleared. It answers how many it let go.
func (s *Store) ReleaseHeld(ctx context.Context, account model.AccountID) (int, error) {
	var n int64
	err := s.write(ctx, "release held", func(tx execer) error {
		res, err := tx.ExecContext(ctx, `UPDATE pending_action SET action = json_remove(action, '$.holdUntil')
			WHERE json_extract(action, '$.kind') = ? AND json_extract(action, '$.holdUntil') IS NOT NULL
			AND (? = '' OR account = ?)`, string(model.ActionSend), string(account), string(account))
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return int(n), err
}

// ForgetSourceUID is for a folder renumbered since the change was queued: the uid means nothing
// now, so its message is found again by Message-ID.
func (s *Store) ForgetSourceUID(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `UPDATE pending_action SET source_uid = 0 WHERE id = ?`, id)
	return wrap("forget source uid", err)
}

// SettleMove is for after the server moved a message: it takes newUID when the server said it
// (UIDPLUS), else (0) the unnumbered row goes, and the next sync brings it back numbered.
func (s *Store) SettleMove(ctx context.Context, message model.MessageID, newUID uint32) error {
	return s.write(ctx, "settle move", func(tx execer) error {
		if newUID == 0 {
			_, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id = ? AND uid = 0`, int64(message))
			return err
		}
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM message WHERE id = ? AND uid = 0`, int64(message)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return number(ctx, tx, int64(message), int64(newUID))
	})
}

// SettleSend is for a draft the server took for sending, in one step: the send (action) is done,
// the row becomes the owner's copy in Sent (unnumbered, holding copy, dated date), and a fileSent
// is queued with where the draft stood, to file the copy on the server and remove the draft there;
// its id is returned. Without a Sent folder the row just goes, and the id is 0. A protected copy
// marks the row, which keeps the subject and preview it was written with.
func (s *Store) SettleSend(ctx context.Context, action int64, draft model.MessageID, copy []byte, date time.Time, protected bool) (int64, error) {
	if copy == nil {
		copy = []byte{}
	}
	var filed int64
	err := s.write(ctx, "settle send", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, action); err != nil {
			return err
		}
		from, err := sourceOf(ctx, tx, draft)
		if err != nil {
			return err
		}
		sent, err := folderOfKind(ctx, tx, from.account, model.FolderSent)
		if errors.Is(err, ErrNoSuchFolder) {
			_, err = tx.ExecContext(ctx, `DELETE FROM message WHERE id = ?`, int64(draft))
			return err
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message SET folder = ?, uid = 0, date = ?, is_read = 1,
			not_sent = NULL, submitted_to = NULL, protection = NULL, is_protected = MAX(is_protected, ?),
			is_decrypted = CASE WHEN ? THEN 1 ELSE is_decrypted END WHERE id = ?`,
			sent, date.UnixNano(), protected, protected, int64(draft)); err != nil {
			return err
		}
		if err := putBody(ctx, tx, int64(draft), copy); err != nil {
			return err
		}
		if err := settleSealedSend(ctx, tx, int64(draft), protected); err != nil {
			return err
		}
		if err := reindex(ctx, tx, int64(draft), nil); err != nil {
			return err
		}
		// The row is no longer the Graph draft it was (the fileSent queued names it): Sent's next
		// sync gives it Graph's copy.
		if from, err = withGraphID(ctx, tx, draft, from); err != nil {
			return err
		}
		if from.graph.Valid {
			if _, err := tx.ExecContext(ctx, `DELETE FROM graph_message WHERE message = ?`, int64(draft)); err != nil {
				return err
			}
		}
		filed, err = queue(ctx, tx, model.FileSent(draft), from)
		return err
	})
	return filed, err
}

// RefuseSend is for a draft the server refused for good: the send is done with, and the draft
// stays, marked with why.
func (s *Store) RefuseSend(ctx context.Context, action int64, draft model.MessageID, reason model.SendRefusal) error {
	if !reason.Valid() {
		return &storeError{op: "refuse send", err: errors.New("not a send refusal")}
	}
	return s.write(ctx, "refuse send", func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_action WHERE id = ?`, action); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE message SET not_sent = ? WHERE id = ?`, string(reason), int64(draft))
		return err
	})
}

// SubmittedTo is the lowercase addresses the server has already taken the draft for, kept until
// it is sent whole, so a send tried again goes only to the rest.
func (s *Store) SubmittedTo(ctx context.Context, draft model.MessageID) (map[string]bool, error) {
	var data sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT submitted_to FROM message WHERE id = ?`, int64(draft)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchMessage
	}
	if err != nil {
		return nil, wrap("submitted to", err)
	}
	return decodeSubmitted(data.String), nil
}

func decodeSubmitted(data string) map[string]bool {
	var list []string
	_ = json.Unmarshal([]byte(data), &list) // unreadable is none
	out := map[string]bool{}
	for _, a := range list[:min(len(list), maxSubmitted)] {
		out[a] = true
	}
	return out
}

// AddSubmitted records that the server has taken the draft for addresses too.
func (s *Store) AddSubmitted(ctx context.Context, draft model.MessageID, addresses []string) error {
	return s.write(ctx, "add submitted", func(tx execer) error {
		var data sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT submitted_to FROM message WHERE id = ?`, int64(draft)).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchMessage
		}
		if err != nil {
			return err
		}
		all := decodeSubmitted(data.String)
		for _, a := range addresses {
			all[strings.ToLower(a)] = true
		}
		list := make([]string, 0, len(all))
		for a := range all {
			list = append(list, a)
		}
		slices.Sort(list)
		b, err := json.Marshal(list[:min(len(list), maxSubmitted)])
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE message SET submitted_to = ? WHERE id = ?`, string(b), int64(draft))
		return err
	})
}

// MarkProtected is for a message the server keeps protected while the row holds it as written:
// the server's outer headers never overwrite its subject and preview.
func (s *Store) MarkProtected(ctx context.Context, message model.MessageID) error {
	_, err := s.exec(ctx, `UPDATE message SET is_protected = 1, is_decrypted = 1 WHERE id = ?`, int64(message))
	return wrap("mark protected", err)
}

// QueueStanding is how an account's queued changes of one area stand (QueueStandings): how many,
// since when the oldest waits (zero when none says), the most tries one has failed, and that one's
// last code. It names no change, message or folder.
type QueueStanding struct {
	Account model.AccountID
	// Area is "mail" (a message's or a folder's change), "send", "calendar" or "contacts".
	Area     string
	Count    int
	Oldest   time.Time
	Attempts int
	Code     string
}

// QueueStandings is how every account's queued changes stand, per area: those of mail and sends,
// and the owner's calendar and contact changes not yet on their server.
func (s *Store) QueueStandings(ctx context.Context) ([]QueueStanding, error) {
	var out []QueueStanding
	// The change most tried of each account and area names the code: the newest of those when
	// several are tried as often.
	// An event's or a contact's code is its last try's while its tries count (they start again at a
	// change sent in part).
	rows, err := s.readDB(ctx).QueryContext(ctx, `WITH queued AS (
			SELECT id, account, CASE WHEN json_extract(action, '$.kind') = ? THEN 'send' ELSE 'mail' END AS area,
				queued_at, attempts, code FROM pending_action
			UNION ALL
			SELECT id, account, 'calendar', queued_at, attempts, CASE WHEN attempts > 0 THEN code ELSE '' END FROM event
				WHERE account IS NOT NULL AND pending_json IS NOT NULL
			UNION ALL
			SELECT id, account, 'contacts', queued_at, attempts, CASE WHEN attempts > 0 THEN code ELSE '' END FROM contact
				WHERE pending_change IS NOT NULL),
		ranked AS (
			SELECT account, area, code, ROW_NUMBER() OVER (PARTITION BY account, area ORDER BY attempts DESC, id DESC) AS rank
			FROM queued)
		SELECT q.account, q.area, count(*), COALESCE(MIN(NULLIF(q.queued_at, 0)), 0), MAX(q.attempts),
			(SELECT r.code FROM ranked r WHERE r.account = q.account AND r.area = q.area AND r.rank = 1)
		FROM queued q GROUP BY q.account, q.area`, string(model.ActionSend))
	if err != nil {
		return nil, wrap("queue standings", err)
	}
	defer rows.Close()
	for rows.Next() {
		var q QueueStanding
		var account string
		var oldest int64
		if err := rows.Scan(&account, &q.Area, &q.Count, &oldest, &q.Attempts, &q.Code); err != nil {
			return nil, wrap("queue standings", err)
		}
		q.Account, q.Oldest = model.AccountID(account), queuedAt(oldest)
		out = append(out, q)
	}
	return out, wrap("queue standings", rows.Err())
}
