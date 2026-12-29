// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Upkeep is the store's own work in the background: what a migration leaves to be done to the
// data (a migration changes only the schema, in milliseconds), done in groups of the lowest class
// through the write gate, each under maxHold, so the owner's writes and sync's never wait for more
// than one group. Each step resumes where it stopped, after a stop or a restart.

// opFill is the write gate's name of a group of the conversations' fill.
const opFill = "fill conversations"

// UpkeepOptions are what the upkeep asks of its host.
type UpkeepOptions struct {
	// FreeSpace is the bytes free on the disk the store is on; nil (or an error) is never short.
	FreeSpace func() (int64, error)
	// DecodeName is an attachment name a sync kept before it decoded them, decoded
	// (mime.FileName); nil leaves the names' decoding (namesStep) for a run that has one.
	DecodeName func(string) string
	// NamesFromBody is the names a held body gives its parts, by section (the reader's, for the
	// parts the sender named); nil leaves the files kept without a name for their opening.
	NamesFromBody func(raw []byte) map[string]string
	// EventSeries is the series a calendar object the store keeps reads as (Graph's JSON for a
	// Graph account, else iCalendar), for the join links' fill (joinsStep); nil leaves the fill
	// for a run that has one.
	EventSeries func(object []byte, graph bool) (model.EventSeries, bool)
}

// spaceMargin is the room the upkeep leaves free on the store's disk beside four times the last
// group of the body move: a group writes its bodies before the pages they leave are free again.
const spaceMargin = 64 << 20

// RunUpkeep runs the upkeep's steps in order until each is done or ctx ends; a ctx that ends is no
// error. The steps: the conversations' fill (fillStep), the copies' (copiesStep), the people's
// (peopleStep), the attachment names' decoding (namesStep), the search index's merge (mergeStep), the body move (moveStep) and the message
// table's compaction (compactStep); the last two wait while the disk is short of room for their
// next group (roomFor). After the fills, and again at the end, when a step did any work or the
// mailbox has grown by statsGrowth since they were last kept (a new install's first mail too),
// SQLite's figures are brought up to date (keepStatistics), so it plans with real figures.
func (s *Store) RunUpkeep(ctx context.Context, o UpkeepOptions) error {
	s.upkeepRuns.Add(1)
	defer s.upkeepRuns.Add(-1)
	s.upkeepBegunAt.Store(s.upkeepWants.Load())
	roomy := func(step func(context.Context) (bool, error)) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			if err := s.roomFor(ctx, o); err != nil {
				return false, err
			}
			return step(ctx)
		}
	}
	changed := false
	statistics := func(ctx context.Context) (bool, error) {
		due, newest, err := s.statisticsDue(ctx)
		if err != nil || !changed && !due {
			return true, err
		}
		changed = false
		if err := s.keepStatistics(ctx); err != nil || ctx.Err() != nil {
			return true, err
		}
		return true, s.statisticsKept(ctx, newest)
	}
	steps := []func(context.Context) (bool, error){s.fillStep, s.copiesStep, s.peopleStep, s.peopleAccountStep, s.namesStep(o.DecodeName, o.NamesFromBody),
		s.joinsStep(o.EventSeries), s.mergeStep, statistics,
		roomy(s.moveStep), roomy(s.compactStep), statistics}
	// Removals cut off go first; one that fails is tried again at the next run, and keeps none of
	// the other steps from theirs.
	var leavingErr error
	for ctx.Err() == nil {
		done, err := s.leavingStep(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			leavingErr = err
			break
		}
		if done {
			break
		}
	}
	for _, step := range steps {
		for groups := 0; ctx.Err() == nil; groups++ {
			done, err := step(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if done {
				changed = changed || groups > 0
				break
			}
		}
	}
	return leavingErr
}

// lowSpaceTimer fires once the upkeep has waited d for room (Store.lowSpaceAfter).
func (s *Store) lowSpaceTimer(d time.Duration) <-chan time.Time {
	if s.lowSpaceAfter != nil {
		return s.lowSpaceAfter(d)
	}
	return time.After(d)
}

// roomFor waits while the store's disk has less free than four times the body move's last group
// and spaceMargin, looking again every lowSpaceWait, until ctx ends.
func (s *Store) roomFor(ctx context.Context, o UpkeepOptions) error {
	if o.FreeSpace == nil {
		return nil
	}
	for {
		free, err := o.FreeSpace()
		last := min(s.lastGroupBytes.Load(), (math.MaxInt64-spaceMargin)/4)
		if err != nil || free >= 4*last+spaceMargin {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.lowSpaceTimer(s.lowSpaceWait):
		}
	}
}

// opMerge is the write gate's name of a group of the search index's merge.
const opMerge = "merge search index"

// mergePages is how many pages one group of the merge asks FTS5 to write: its least. Measured on
// 250,000 messages, a step of one page is a millisecond or two, and one in ten (a level ending, its
// segments let go of) 15 to 30 ms whatever it is asked, about 12 ms of it FTS5's own work: a larger
// step only adds to that.
const mergePages = 1

// mergeStep is one group of the search index's merge: FTS5's incremental merge of its segments
// into one, mergePages at a time. Each write of mail adds a segment, which FTS5 merges only level
// by level, so a word checked through the index (find.go) would seek in each of a dozen or more;
// merged, it seeks in one. done is whether the index is one segment, or the merge did nothing.
//
// A group carries on the merge under way, or merges a level that has filled (a positive merge);
// only when it finds none does it begin merging every segment into one (a negative merge). A
// negative merge gathers every segment there is into the merge it begins, the ones written since
// included, so asked for between writes it is never done, and the index grows to FTS5's 2000
// segments, where every write of it fails; a positive one finishes it, a store already there too.
// FTS5 tells a merge that did nothing by total_changes growing by less than two.
func (s *Store) mergeStep(ctx context.Context) (bool, error) {
	var done bool
	err := s.writeClassRows(ctx, classUpkeep, opMerge, 0, func(tx execer) error {
		var segments int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT segid) FROM message_fts_idx`).Scan(&segments); err != nil {
			return err
		}
		if segments <= 1 {
			done = true
			return nil
		}
		merged := func(pages int) (bool, error) {
			var before, after int64
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
				return false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO message_fts (message_fts, rank) VALUES ('merge', ?)`, pages); err != nil {
				return false, err
			}
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
				return false, err
			}
			return after-before >= 2, nil
		}
		worked, err := merged(mergePages)
		if err != nil || worked {
			return err
		}
		worked, err = merged(-mergePages)
		done = !worked
		return err
	})
	return done, err
}

// UpkeepWanted is told when the upkeep may have work again after it was done: a folder's kind
// changed (which starts the people's or the copies' fill again).
func (s *Store) UpkeepWanted() <-chan struct{} { return s.wake }

// UpkeepIdle is whether the upkeep is at rest: no run of it under way, and none wanted since the
// last one began (a test waits for it before it asks for more). The runs are read last: a run
// that begins after the wants were read is seen under way, never taken for rest.
func (s *Store) UpkeepIdle() bool {
	begun, wants := s.upkeepBegunAt.Load(), s.upkeepWants.Load()
	return begun >= wants && s.upkeepRuns.Load() == 0
}

// wantUpkeep tells UpkeepWanted, once however often it is called before it is read.
func (s *Store) wantUpkeep() {
	s.upkeepWants.Add(1)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// fillStep is one group of the conversations' fill, a transaction of the upkeep's class, the first
// of these still to do: the Inboxes
// of the accounts not filled, the owner's first screen, each a group of its messages at a time,
// newest first, their threads' rows recounted, the Inbox read from its conversations once its last
// group is done; then each account's threads in their order, a group at a time, recounted, its
// last group marking it and every folder of it filled. Each group's progress is kept in its
// transaction. done is whether every account is filled.
func (s *Store) fillStep(ctx context.Context) (done bool, err error) {
	if err := s.readAhead(ctx, s.warmFill); err != nil {
		return false, err
	}
	sizer := s.sizer(classUpkeep, opFill)
	n := max(1, sizer.size())
	err = s.writeClassRows(ctx, classUpkeep, opFill, n, func(tx execer) error {
		return sizer.group(n, func() error {
			var stepErr error
			done, stepErr = fillGroup(ctx, tx, n)
			return stepErr
		})
	})
	if err != nil {
		return false, err
	}
	return done, nil
}

// fillGroup is fillStep's work in its transaction, n rows or threads at most.
func fillGroup(ctx context.Context, tx execer, n int) (bool, error) {
	// An account the triggers have not kept from its start (none should be) is filled too.
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO conversation_fill (account, thread, done, cleared)
		SELECT id, NULL, 0, 0 FROM account`); err != nil {
		return false, err
	}
	var account string
	var at sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT account, thread FROM conversation_fill WHERE done = 0
		ORDER BY account LIMIT 1`).Scan(&account, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if found, err := inboxGroup(ctx, tx, n); found || err != nil {
		return false, err
	}
	threadsQuery, args := `SELECT DISTINCT thread FROM message WHERE account = ? AND thread >= '' ORDER BY thread LIMIT ?`,
		[]any{account, n}
	if at.Valid {
		threadsQuery, args = `SELECT DISTINCT thread FROM message WHERE account = ? AND thread > ? ORDER BY thread LIMIT ?`,
			[]any{account, at.String, n}
	}
	threads, err := textColumn(ctx, tx, threadsQuery, args...)
	if err != nil {
		return false, err
	}
	if len(threads) > 0 {
		if err := recountOnce(ctx, tx, account, threads, false); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE conversation_fill SET thread = ? WHERE account = ?`,
			threads[len(threads)-1], account); err != nil {
			return false, err
		}
	}
	if len(threads) < n {
		if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_recounted WHERE account = ?`, account); err != nil {
			return false, err
		}
		_, err := tx.ExecContext(ctx, `UPDATE conversation_fill SET done = 1 WHERE account = ?`, account)
		return false, err
	}
	return false, nil
}

// textColumn is the first column of a query's rows, as text.
func textColumn(ctx context.Context, tx execer, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// convKey is a conversation row's place: a folder, a thread and a view.
type convKey struct {
	folder       int64
	thread, view string
}

// newestOf is a newest message of a row (id, date), none while id is 0.
type newestOf struct{ id, date int64 }

func (n *newestOf) take(id, date int64) {
	if n.id == 0 || date > n.date || date == n.date && id > n.id {
		n.id, n.date = id, date
	}
}

func (n newestOf) values() (any, any) {
	if n.id == 0 {
		return nil, nil
	}
	return n.id, n.date
}

// convCount is a conversation row being counted from its messages.
type convCount struct {
	account                   string
	newest                    newestOf
	first                     int64
	count, unread, flagged    int64
	attached                  int64
	unreadN, flaggedN, attchN newestOf
}

// refillThreads puts in place of the account's threads' conversation rows the rows their messages
// make, each a recount.
func refillThreads(ctx context.Context, tx execer, account string, threads []string) error {
	list, err := json.Marshal(threads)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM conversation WHERE folder IN (SELECT id FROM folder WHERE account = ?)
		AND thread IN (SELECT value FROM json_each(?))`, account, string(list)); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, folder, thread, date, inbox_class, is_read, is_flagged, has_attachment
		FROM message WHERE account = ? AND thread IN (SELECT value FROM json_each(?))`, account, string(list))
	if err != nil {
		return err
	}
	counts := map[convKey]*convCount{}
	var order []convKey
	for rows.Next() {
		var id, folder, date, read, flagged, attached int64
		var thread, class string
		if err := rows.Scan(&id, &folder, &thread, &date, &class, &read, &flagged, &attached); err != nil {
			rows.Close()
			return err
		}
		for _, view := range []string{"all", class} {
			k := convKey{folder: folder, thread: thread, view: view}
			c := counts[k]
			if c == nil {
				c = &convCount{account: account, first: id}
				counts[k] = c
				order = append(order, k)
			}
			c.count++
			c.first = min(c.first, id)
			c.newest.take(id, date)
			if read == 0 {
				c.unread++
				c.unreadN.take(id, date)
			}
			if flagged != 0 {
				c.flagged++
				c.flaggedN.take(id, date)
			}
			if attached != 0 {
				c.attached++
				c.attchN.take(id, date)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range order {
		c := counts[k]
		nu, nud := c.unreadN.values()
		nf, nfd := c.flaggedN.values()
		na, nad := c.attchN.values()
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversation (folder, thread, view, account, newest, newest_date, first,
			count, unread, flagged, attached, newest_unread, newest_unread_date, newest_flagged, newest_flagged_date,
			newest_attached, newest_attached_date) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			k.folder, k.thread, k.view, c.account, c.newest.id, c.newest.date, c.first, c.count, c.unread, c.flagged,
			c.attached, nu, nud, nf, nfd, na, nad); err != nil {
			return fmt.Errorf("conversation: %w", err)
		}
	}
	return nil
}

// inboxGroup recounts the threads of a group of n messages of the first Inbox not filled of an
// account not filled, newest first from where its fill stopped; found is whether there was one.
// Its last group marks it filled: every thread it holds has been recounted then, and a thread
// that comes to it after was not there, so the triggers count it from nothing.
func inboxGroup(ctx context.Context, tx execer, n int) (found bool, err error) {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO conversation_filled (folder, date, id, done)
		SELECT f.id, NULL, NULL, 0 FROM folder f JOIN conversation_fill cf ON cf.account = f.account
		WHERE f.kind = 'inbox' AND cf.done = 0`); err != nil {
		return false, err
	}
	var folder int64
	var account string
	var date, id sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT ff.folder, f.account, ff.date, ff.id FROM conversation_filled ff
		JOIN folder f ON f.id = ff.folder JOIN conversation_fill cf ON cf.account = f.account
		WHERE ff.done = 0 AND cf.done = 0 ORDER BY ff.folder LIMIT 1`).Scan(&folder, &account, &date, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	q, args := `SELECT id, date, thread FROM message WHERE folder = ? ORDER BY date DESC, id DESC LIMIT ?`, []any{folder, n}
	if date.Valid {
		q, args = `SELECT id, date, thread FROM message WHERE folder = ? AND (date, id) < (?, ?)
			ORDER BY date DESC, id DESC LIMIT ?`, []any{folder, date.Int64, id.Int64, n}
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	var threads []string
	seen := map[string]bool{}
	var last [2]int64
	got := 0
	for rows.Next() {
		var mid, mdate int64
		var thread string
		if err := rows.Scan(&mid, &mdate, &thread); err != nil {
			rows.Close()
			return false, err
		}
		got++
		last = [2]int64{mdate, mid}
		if !seen[thread] {
			seen[thread] = true
			threads = append(threads, thread)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(threads) > 0 {
		if err := recountOnce(ctx, tx, account, threads, true); err != nil {
			return false, err
		}
	}
	if got < n {
		_, err = tx.ExecContext(ctx, `UPDATE conversation_filled SET done = 1 WHERE folder = ?`, folder)
		return true, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE conversation_filled SET date = ?, id = ? WHERE folder = ?`, last[0], last[1], folder)
	return true, err
}

// recountOnce recounts the account's threads the fill has not recounted yet: an Inbox's fill
// (inbox) notes those it recounts, so a thread met again in it, or in the account's fill after,
// is not recounted again (the triggers keep it right); the account's fill lets go of the notes of
// the threads it passes.
func recountOnce(ctx context.Context, tx execer, account string, threads []string, inbox bool) error {
	list, err := json.Marshal(threads)
	if err != nil {
		return err
	}
	fresh, err := textColumn(ctx, tx, `SELECT j.value FROM json_each(?) j WHERE NOT EXISTS
		(SELECT 1 FROM conversation_recounted r WHERE r.account = ? AND r.thread = j.value)`, string(list), account)
	if err != nil {
		return err
	}
	if len(fresh) > 0 {
		if err := refillThreads(ctx, tx, account, fresh); err != nil {
			return err
		}
	}
	if inbox {
		list, err := json.Marshal(fresh)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO conversation_recounted (account, thread)
			SELECT ?, value FROM json_each(?)`, account, string(list))
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM conversation_recounted WHERE account = ? AND thread IN
		(SELECT value FROM json_each(?))`, account, string(list))
	return err
}
