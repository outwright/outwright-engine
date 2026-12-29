// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// Conversations kept on write: a list's rows and the folders' unread counts are kept by the
// database as the messages change, so a list reads one page of an index and a count reads a
// number, whatever the mailbox's size.
//
// A conversation row is one thread in one folder in one view: 'all' (every message of the thread
// there) or a class ('focused', 'other': the messages of that class). It holds ids, dates and
// numbers only, never a subject or a preview, so what is sealed stays sealed: the newest message
// and its date, the thread's first (lowest) message id, how many messages, how many unread,
// flagged and with files, and for each filter the newest message matching it and its date.
//
// The triggers on message keep the rows by constant work per message changed: a message added
// counts in and is compared with the newest; one taken away counts out, and only when it was the
// newest (or the first, or a filter's newest) is the next one looked up, through the thread's index,
// which a migration need not build (an index built on a large mailbox holds the store for seconds
// at launch). A row's unread changes the folder's counters, by the trigger on conversation.
//
// The rows are filled from the messages held before they existed by the fill (fillStep): the
// Inboxes first, newest mail first, then every account's threads in their order, in groups, each
// thread's rows recounted and put in place of what is there. The triggers keep every row from the
// migration on: a row of a thread the fill has not reached yet counts only what changed since,
// never more than the thread holds, so it goes when the thread leaves the folder and is replaced by
// the fill's recount otherwise; a row the fill has made is right and the triggers keep it so. A
// folder's rows and counters are read only once it is filled (its account's fill done,
// conversation_fill, or an Inbox's own, conversation_filled); its list and counts read the
// messages as before until then.

// convMessage is how the triggers refer to the message changed: NEW or OLD.
type convMessage string

// convViews are the views a message counts in: every message in 'all', and each in its class.
func (x convMessage) views() []string {
	return []string{`'all'`, string(x) + `.inbox_class`}
}

// convPlace is the conversation row of message x in view.
func convPlace(x convMessage, view string) string {
	return `folder = ` + string(x) + `.folder AND thread = ` + string(x) + `.thread AND view = ` + view
}

// convNewest is the newest message (id, date) of x's thread in its folder in view that matches
// condition ("" for every one), looked up through the thread's index (message_thread: account,
// thread, date), newest first, so it stops at the first that is in the folder and the view.
func convNewest(x convMessage, view, condition string) string {
	class := ` AND inbox_class = ` + view
	if view == `'all'` {
		class = ``
	}
	return `SELECT id, date FROM message WHERE account = ` + string(x) + `.account AND thread = ` + string(x) +
		`.thread AND folder = ` + string(x) + `.folder` + class + condition + ` ORDER BY date DESC, id DESC LIMIT 1`
}

// convFirst is the lowest message id of x's thread in its folder in view.
func convFirst(x convMessage, view string) string {
	class := ` AND inbox_class = ` + view
	if view == `'all'` {
		class = ``
	}
	return `SELECT MIN(id) FROM message WHERE account = ` + string(x) + `.account AND thread = ` + string(x) +
		`.thread AND folder = ` + string(x) + `.folder` + class
}

// convFilters are the filters a row keeps the newest message of: its columns' stem and the
// condition on a message.
var convFilters = []struct{ column, condition string }{
	{"newest_unread", "is_read = 0"},
	{"newest_flagged", "is_flagged != 0"},
	{"newest_attached", "has_attachment != 0"},
}

// convAdd counts message x into its rows: added to a row that exists, or a row of its own.
func convAdd(x convMessage) string {
	var b strings.Builder
	m := string(x)
	for _, view := range x.views() {
		b.WriteString(`INSERT INTO conversation (folder, thread, view, account, newest, newest_date, first, count, unread,
				flagged, attached, newest_unread, newest_unread_date, newest_flagged, newest_flagged_date,
				newest_attached, newest_attached_date)
			SELECT ` + m + `.folder, ` + m + `.thread, ` + view + `, ` + m + `.account, ` + m + `.id, ` + m + `.date, ` + m + `.id, 1, `)
		b.WriteString(m + `.is_read = 0, ` + m + `.is_flagged != 0, ` + m + `.has_attachment != 0`)
		for _, f := range convFilters {
			b.WriteString(`, CASE WHEN ` + m + `.` + f.condition + ` THEN ` + m + `.id END, CASE WHEN ` + m + `.` + f.condition +
				` THEN ` + m + `.date END`)
		}
		b.WriteString(` WHERE true
			ON CONFLICT (folder, thread, view) DO UPDATE SET count = count + 1, unread = unread + excluded.unread,
				flagged = flagged + excluded.flagged, attached = attached + excluded.attached,
				first = MIN(first, excluded.first),
				newest = CASE WHEN (excluded.newest_date, excluded.newest) > (newest_date, newest)
					THEN excluded.newest ELSE newest END,
				newest_date = CASE WHEN (excluded.newest_date, excluded.newest) > (newest_date, newest)
					THEN excluded.newest_date ELSE newest_date END`)
		for _, f := range convFilters {
			c, d := f.column, f.column+`_date`
			newer := `excluded.` + c + ` IS NOT NULL AND (` + c + ` IS NULL OR (excluded.` + d + `, excluded.` + c + `) > (` + d + `, ` + c + `))`
			b.WriteString(`,
				` + c + ` = CASE WHEN ` + newer + ` THEN excluded.` + c + ` ELSE ` + c + ` END,
				` + d + ` = CASE WHEN ` + newer + ` THEN excluded.` + d + ` ELSE ` + d + ` END`)
		}
		b.WriteString(";\n")
	}
	return b.String()
}

// convRemove counts message x out of its rows: a row left with none goes; the newest, the first
// and a filter's newest, when x was one, are looked up again.
func convRemove(x convMessage) string {
	var b strings.Builder
	m := string(x)
	for _, view := range x.views() {
		place := convPlace(x, view)
		b.WriteString(`UPDATE conversation SET count = count - 1, unread = unread - (` + m + `.is_read = 0),
				flagged = flagged - (` + m + `.is_flagged != 0), attached = attached - (` + m + `.has_attachment != 0)
			WHERE ` + place + `;
			DELETE FROM conversation WHERE ` + place + ` AND count <= 0;
			UPDATE conversation SET (newest, newest_date) = (` + convNewest(x, view, "") + `)
			WHERE ` + place + ` AND newest = ` + m + `.id;
			UPDATE conversation SET first = (` + convFirst(x, view) + `) WHERE ` + place + ` AND first = ` + m + `.id;
`)
		for _, f := range convFilters {
			b.WriteString(`UPDATE conversation SET (` + f.column + `, ` + f.column + `_date) = (` +
				convNewest(x, view, ` AND `+f.condition) + `) WHERE ` + place + ` AND ` + f.column + ` = ` + m + `.id;
`)
		}
	}
	return b.String()
}

// convCounter is a change to the folder's unread counters by a conversation row's unread, sign
// '+' or '-', row NEW or OLD.
func convCounter(row, sign, unread string) string {
	return `UPDATE folder SET
		unread_count = unread_count ` + sign + ` CASE WHEN ` + row + `.view = 'all' THEN ` + unread + ` ELSE 0 END,
		unread_focused = unread_focused ` + sign + ` CASE WHEN ` + row + `.view = 'focused' THEN ` + unread + ` ELSE 0 END,
		unread_other = unread_other ` + sign + ` CASE WHEN ` + row + `.view = 'other' THEN ` + unread + ` ELSE 0 END
		WHERE id = ` + row + `.folder;`
}

// conversationsMigration is the schema of the conversations, the counters and the fill, and the
// triggers that keep them: no data is moved (the fill does that, in the background). It is a
// migration: once released it never changes.
func conversationsMigration() string {
	return `CREATE TABLE conversation (
		folder               INTEGER NOT NULL REFERENCES folder(id) ON DELETE CASCADE,
		thread               TEXT NOT NULL,
		view                 TEXT NOT NULL,
		account              TEXT NOT NULL,
		newest               INTEGER,
		newest_date          INTEGER,
		first                INTEGER,
		count                INTEGER NOT NULL,
		unread               INTEGER NOT NULL,
		flagged              INTEGER NOT NULL,
		attached             INTEGER NOT NULL,
		newest_unread        INTEGER,
		newest_unread_date   INTEGER,
		newest_flagged       INTEGER,
		newest_flagged_date  INTEGER,
		newest_attached      INTEGER,
		newest_attached_date INTEGER,
		PRIMARY KEY (folder, thread, view)
	);
	CREATE INDEX conversation_list ON conversation(folder, view, newest_date, newest);
	CREATE INDEX conversation_unread ON conversation(folder, view, newest_unread_date, newest_unread)
		WHERE newest_unread IS NOT NULL;
	CREATE INDEX conversation_flagged ON conversation(folder, view, newest_flagged_date, newest_flagged)
		WHERE newest_flagged IS NOT NULL;
	CREATE INDEX conversation_attached ON conversation(folder, view, newest_attached_date, newest_attached)
		WHERE newest_attached IS NOT NULL;
	ALTER TABLE folder ADD COLUMN unread_count INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE folder ADD COLUMN unread_focused INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE folder ADD COLUMN unread_other INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE conversation_fill (
		account TEXT PRIMARY KEY REFERENCES account(id) ON DELETE CASCADE,
		thread  TEXT,
		done    INTEGER NOT NULL,
		cleared INTEGER NOT NULL
	);
	INSERT INTO conversation_fill (account, thread, done, cleared) SELECT id, NULL, 0, 1 FROM account;
	CREATE TABLE conversation_filled (
		folder INTEGER PRIMARY KEY REFERENCES folder(id) ON DELETE CASCADE,
		date   INTEGER,
		id     INTEGER,
		done   INTEGER NOT NULL
	);
	CREATE TABLE conversation_recounted (
		account TEXT NOT NULL REFERENCES account(id) ON DELETE CASCADE,
		thread  TEXT NOT NULL,
		PRIMARY KEY (account, thread)
	) WITHOUT ROWID;
	CREATE TRIGGER conversation_account AFTER INSERT ON account BEGIN
		INSERT OR IGNORE INTO conversation_fill (account, thread, done, cleared) VALUES (NEW.id, NULL, 1, 1);
	END;
	CREATE TRIGGER conversation_added AFTER INSERT ON message BEGIN
	` + convAdd("NEW") + `END;
	CREATE TRIGGER conversation_removed AFTER DELETE ON message BEGIN
	` + convRemove("OLD") + `END;
	CREATE TRIGGER conversation_changed AFTER UPDATE OF account, folder, thread, date, inbox_class, is_read, is_flagged,
		has_attachment ON message
	WHEN OLD.account IS NOT NEW.account OR OLD.folder IS NOT NEW.folder OR OLD.thread IS NOT NEW.thread
		OR OLD.date IS NOT NEW.date OR OLD.inbox_class IS NOT NEW.inbox_class OR OLD.is_read IS NOT NEW.is_read
		OR OLD.is_flagged IS NOT NEW.is_flagged OR OLD.has_attachment IS NOT NEW.has_attachment BEGIN
	` + convRemove("OLD") + convAdd("NEW") + `END;
	CREATE TRIGGER conversation_counted AFTER INSERT ON conversation WHEN NEW.unread != 0 BEGIN
		` + convCounter("NEW", "+", "NEW.unread") + `
	END;
	CREATE TRIGGER conversation_uncounted AFTER DELETE ON conversation WHEN OLD.unread != 0 BEGIN
		` + convCounter("OLD", "-", "OLD.unread") + `
	END;
	CREATE TRIGGER conversation_recounted AFTER UPDATE OF unread ON conversation WHEN OLD.unread != NEW.unread BEGIN
		` + convCounter("NEW", "+", "(NEW.unread - OLD.unread)") + `
	END`
}

// ListRow is one row of a list: the newest message of its thread there (in the list's view, with
// its filter), ThreadCount the thread's messages in the folder of every class, and the thread's
// first message in the folder, which names the thread as it is listed.
type ListRow struct {
	Row   model.MessageRow
	First model.MessageID
}

// listedFolder is a folder a list reads: its id, account, and whether its account's conversations
// are filled.
type listedFolder struct {
	id      model.FolderID
	account model.AccountID
	filled  bool
}

// fillJoin is a folder f's account's fill and the folder's own, for filledColumn.
const fillJoin = ` LEFT JOIN conversation_fill cf ON cf.account = f.account LEFT JOIN conversation_filled ff ON ff.folder = f.id`

// filledColumn is whether folder f's conversations are filled: its account's, or the folder's own
// (an Inbox, filled first).
const filledColumn = `(COALESCE(cf.done, 0) OR COALESCE(ff.done, 0))`

// listedFolders is the folder a list reads, or (folder 0) every account's Inbox.
func (s *Store) listedFolders(ctx context.Context, folder model.FolderID) ([]listedFolder, error) {
	q, args := `SELECT f.id, f.account, `+filledColumn+` FROM folder f`+fillJoin+` WHERE f.kind = 'inbox' AND f.account NOT IN `+hiddenAccounts+` ORDER BY f.id LIMIT ?`,
		[]any{maxFolders}
	if folder != 0 {
		q, args = `SELECT f.id, f.account, `+filledColumn+` FROM folder f`+fillJoin+` WHERE f.id = ?`, []any{int64(folder)}
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []listedFolder
	for rows.Next() {
		var id, done int64
		var account string
		if err := rows.Scan(&id, &account, &done); err != nil {
			return nil, err
		}
		out = append(out, listedFolder{id: model.FolderID(id), account: model.AccountID(account), filled: done != 0})
	}
	return out, rows.Err()
}

// listColumns are the conversation row's columns of the newest message of each filter.
var listColumns = map[ListFilter][2]string{
	FilterAll:         {"newest", "newest_date"},
	FilterUnread:      {"newest_unread", "newest_unread_date"},
	FilterFlagged:     {"newest_flagged", "newest_flagged_date"},
	FilterAttachments: {"newest_attached", "newest_attached_date"},
}

// List is a page of a list, newest first, from before: a folder's, or (Folder 0) every account's
// Inbox together, each thread one row. It reads the conversations kept on write, a page of an
// index; a list with a folder whose conversations are not filled yet reads the messages as before.
func (s *Store) List(ctx context.Context, q ListQuery, before Cursor, limit int) ([]ListRow, error) {
	limit = clampLimit(limit, maxRows)
	folders, err := s.listedFolders(ctx, q.Folder)
	if err != nil {
		return nil, wrap("list", err)
	}
	if len(folders) == 0 || limit == 0 {
		return nil, nil
	}
	if slices.ContainsFunc(folders, func(f listedFolder) bool { return !f.filled }) {
		return s.listUnfilled(ctx, q, before, limit)
	}
	inboxes := map[model.AccountID][]model.FolderID{}
	for _, f := range folders {
		inboxes[f.account] = append(inboxes[f.account], f.id)
	}
	var out []ListRow
	for _, f := range folders {
		var page []ListRow
		var err error
		if others := slices.DeleteFunc(slices.Clone(inboxes[f.account]), func(id model.FolderID) bool { return id == f.id }); q.Folder == 0 && len(others) > 0 {
			page, err = s.listFolderOnce(ctx, f, others, q, before, limit)
		} else {
			page, err = s.listFolder(ctx, f, q, before, limit)
		}
		if err != nil {
			return nil, wrap("list", err)
		}
		out = append(out, page...)
	}
	slices.SortFunc(out, func(a, b ListRow) int {
		if c := b.Row.Date.Compare(a.Row.Date); c != 0 {
			return c
		}
		return cmp.Compare(b.Row.ID, a.Row.ID)
	})
	return out[:min(len(out), limit)], nil
}

// listUnfilled is List read from the messages, each row's first message looked up as ThreadFirst does.
func (s *Store) listUnfilled(ctx context.Context, q ListQuery, before Cursor, limit int) ([]ListRow, error) {
	rows, err := s.listToday(ctx, q, before, limit)
	if err != nil {
		return nil, err
	}
	out := make([]ListRow, 0, len(rows))
	for _, r := range rows {
		first, err := s.ThreadFirst(ctx, r.Account, r.Thread, r.Folder)
		if err != nil {
			return nil, err
		}
		out = append(out, ListRow{Row: r, First: first})
	}
	return out, nil
}

// withFirst scans a row of messageColumns, the thread's count and its first message.
type withFirst struct {
	r     scanner
	first *sql.NullInt64
}

func (w withFirst) Scan(dest ...any) error { return w.r.Scan(append(dest, w.first)...) }

// listFolder is a page of one folder's conversations: their rows in the list's view with its
// filter, by the date of the filter's newest message, from before.
func (s *Store) listFolder(ctx context.Context, f listedFolder, q ListQuery, before Cursor, limit int) ([]ListRow, error) {
	view := "all"
	if q.Class != "" {
		view = string(q.Class)
	}
	cols, ok := listColumns[q.Filter]
	if !ok {
		cols = listColumns[FilterAll]
	}
	id, date := "c."+cols[0], "c."+cols[1]
	where, args := `c.folder = ? AND c.view = ? AND `+id+` IS NOT NULL`, []any{int64(f.id), view}
	if len(q.Threads) > 0 {
		var threads []any
		for _, r := range q.Threads[:min(len(q.Threads), maxListThreads)] {
			if r.Account == f.account {
				threads = append(threads, string(r.Thread))
			}
		}
		if len(threads) == 0 {
			return nil, nil
		}
		where, args = where+` AND c.thread IN (`+placeholders(len(threads))+`)`, append(args, threads...)
	}
	if !before.Date.IsZero() || before.ID != 0 {
		where, args = where+` AND (`+date+`, `+id+`) < (?, ?)`, append(args, before.Date.UnixNano(), int64(before.ID))
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+messageColumns+`, a.count, a.first FROM conversation c
		JOIN conversation a ON a.folder = c.folder AND a.thread = c.thread AND a.view = 'all'
		JOIN message m ON m.id = `+id+`
		WHERE `+where+` ORDER BY `+date+` DESC, `+id+` DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ListRow
	for rows.Next() {
		var first sql.NullInt64
		m, err := scanMessage(withFirst{r: rows, first: &first}, s.seal)
		if err != nil {
			return nil, err
		}
		out = append(out, ListRow{Row: m, First: model.MessageID(first.Int64)})
	}
	return out, rows.Err()
}

// maxOnceRounds bounds how many pages listFolderOnce reads of one folder for one page of the list.
const maxOnceRounds = 100

// listFolderOnce is listFolder for one of an account's several Inboxes (others, the rest), each
// thread listed once over them as the messages' own list does: a row is left out when another
// Inbox of the account holds a newer message of its thread in the view with the filter, and its
// count is the thread's messages in every one of them. It reads on until it has a page or the
// folder ends.
func (s *Store) listFolderOnce(ctx context.Context, f listedFolder, others []model.FolderID, q ListQuery,
	before Cursor, limit int) ([]ListRow, error) {
	view := "all"
	if q.Class != "" {
		view = string(q.Class)
	}
	cols, ok := listColumns[q.Filter]
	if !ok {
		cols = listColumns[FilterAll]
	}
	var out []ListRow
	at := before
	for range maxOnceRounds {
		page, err := s.listFolder(ctx, f, q, at, limit)
		if err != nil {
			return nil, err
		}
		for _, r := range page {
			keep, more, err := s.onceAcross(ctx, r.Row, others, view, cols)
			if err != nil {
				return nil, err
			}
			if keep {
				r.Row.ThreadCount += more
				out = append(out, r)
			}
		}
		if len(out) >= limit || len(page) < limit {
			break
		}
		last := page[len(page)-1].Row
		at = Cursor{Date: last.Date, ID: last.ID}
	}
	return out[:min(len(out), limit)], nil
}

// onceAcross is whether row is its thread's row over the account's Inboxes (no other of them holds
// a newer message of it in view matching the filter, cols) and how many messages of the thread
// the others hold.
func (s *Store) onceAcross(ctx context.Context, row model.MessageRow, others []model.FolderID, view string,
	cols [2]string) (bool, int, error) {
	more := 0
	for _, g := range others {
		var count int
		var id, date sql.NullInt64
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT a.count, c.`+cols[0]+`, c.`+cols[1]+` FROM conversation a
			LEFT JOIN conversation c ON c.folder = a.folder AND c.thread = a.thread AND c.view = ?
			WHERE a.folder = ? AND a.thread = ? AND a.view = 'all'`, view, int64(g), string(row.Thread)).Scan(&count, &id, &date)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, 0, err
		}
		at := row.Date.UnixNano()
		if id.Valid && (date.Int64 > at || date.Int64 == at && id.Int64 > int64(row.ID)) {
			return false, 0, nil
		}
		more += count
	}
	return true, more, nil
}

// UnreadCountIn is how many of the folder's messages are unread: its counter, or a count of its
// messages while its conversations are not filled.
func (s *Store) UnreadCountIn(ctx context.Context, folder model.FolderID) (int, error) {
	var n, done int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT f.unread_count, `+filledColumn+` FROM folder f`+fillJoin+` WHERE f.id = ?`,
		int64(folder)).Scan(&n, &done)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, wrap("unread count", err)
	}
	if done == 0 {
		c, err := unreadToday(ctx, s.readDB(ctx), folder, false)
		return c, wrap("unread count", err)
	}
	return int(max(0, n)), nil
}

// NewestMessageID is the highest id a message held has, 0 for none: mail stored after it gets a
// higher one.
func (s *Store) NewestMessageID(ctx context.Context) (model.MessageID, error) {
	var id int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM message`).Scan(&id)
	return model.MessageID(id), wrap("newest message", err)
}

// unreadToday is the folder's unread messages counted (only Focused when focusedOnly), as before
// the counters were kept.
func unreadToday(ctx context.Context, q execer, folder model.FolderID, focusedOnly bool) (int, error) {
	query := `SELECT COUNT(*) FROM message WHERE folder = ? AND is_read = 0`
	if focusedOnly {
		query += ` AND inbox_class = 'focused'`
	}
	var n int
	err := q.QueryRowContext(ctx, query, int64(folder)).Scan(&n)
	return n, err
}

// UnreadCount is the unread mail in every account's Inbox, only Focused when focusedOnly: the
// Inboxes' counters, an Inbox whose conversations are not filled yet counted.
func (s *Store) UnreadCount(ctx context.Context, focusedOnly bool) (int, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT f.id, f.unread_count, f.unread_focused, `+filledColumn+` FROM folder f`+
		fillJoin+` WHERE f.kind = 'inbox' AND f.account NOT IN `+hiddenAccounts+` LIMIT ?`, maxFolders)
	if err != nil {
		return 0, wrap("unread count", err)
	}
	type inbox struct {
		id                   model.FolderID
		all, focused, filled int64
	}
	var inboxes []inbox
	for rows.Next() {
		var i inbox
		var id int64
		if err := rows.Scan(&id, &i.all, &i.focused, &i.filled); err != nil {
			rows.Close()
			return 0, wrap("unread count", err)
		}
		i.id = model.FolderID(id)
		inboxes = append(inboxes, i)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, wrap("unread count", err)
	}
	total := 0
	for _, i := range inboxes {
		n := i.all
		if focusedOnly {
			n = i.focused
		}
		if i.filled == 0 {
			c, err := unreadToday(ctx, s.readDB(ctx), i.id, focusedOnly)
			if err != nil {
				return 0, wrap("unread count", err)
			}
			n = int64(c)
		}
		total += int(max(0, n))
	}
	return total, nil
}

// UnreadMessages is the unread messages of a folder, or (folder 0) of every account's Inbox, not
// only the rows a list shows, at most limit (and at most maxRows*10): thread by thread as the
// unread list shows them, the thread with the newest unread message first.
func (s *Store) UnreadMessages(ctx context.Context, folder model.FolderID, limit int) ([]model.MessageID, error) {
	folders, err := s.listedFolders(ctx, folder)
	if err != nil {
		return nil, wrap("unread messages", err)
	}
	most := clampLimit(limit, maxRows*10)
	if most == 0 {
		return nil, nil
	}
	if slices.ContainsFunc(folders, func(f listedFolder) bool { return !f.filled }) {
		q, args := `SELECT id FROM message WHERE is_read = 0 AND folder IN (SELECT id FROM folder WHERE kind = 'inbox' AND account NOT IN `+hiddenAccounts+`)
			ORDER BY date DESC, id DESC LIMIT ?`, []any{most}
		if folder != 0 {
			q, args = `SELECT id FROM message WHERE is_read = 0 AND folder = ? ORDER BY date DESC, id DESC LIMIT ?`, []any{int64(folder), most}
		}
		ids, err := messageIDs(ctx, s.readDB(ctx), q, args...)
		return ids, wrap("unread messages", err)
	}
	type unread struct {
		id, threadNewest, threadDate, date int64
	}
	var all []unread
	for _, f := range folders {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, c.newest_unread, c.newest_unread_date, m.date FROM conversation c
			JOIN message m ON m.account = c.account AND m.thread = c.thread AND m.folder = c.folder AND m.is_read = 0
			WHERE c.folder = ? AND c.view = 'all' AND c.newest_unread IS NOT NULL
			ORDER BY c.newest_unread_date DESC, c.newest_unread DESC LIMIT ?`, int64(f.id), most)
		if err != nil {
			return nil, wrap("unread messages", err)
		}
		for rows.Next() {
			var u unread
			if err := rows.Scan(&u.id, &u.threadNewest, &u.threadDate, &u.date); err != nil {
				rows.Close()
				return nil, wrap("unread messages", err)
			}
			all = append(all, u)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, wrap("unread messages", err)
		}
	}
	slices.SortFunc(all, func(a, b unread) int {
		return cmp.Or(cmp.Compare(b.threadDate, a.threadDate), cmp.Compare(b.threadNewest, a.threadNewest),
			cmp.Compare(b.date, a.date), cmp.Compare(b.id, a.id))
	})
	out := make([]model.MessageID, 0, min(len(all), most))
	for _, u := range all[:min(len(all), most)] {
		out = append(out, model.MessageID(u.id))
	}
	return out, nil
}

// FolderOfKind is the account's first folder of kind; false when it has none. It reads no count.
func (s *Store) FolderOfKind(ctx context.Context, account model.AccountID, kind model.FolderKind) (model.FolderID, bool, error) {
	var id int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT id FROM folder WHERE account = ? AND kind = ? ORDER BY id LIMIT 1`,
		string(account), string(kind)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, wrap("folder of kind", err)
	}
	return model.FolderID(id), true, nil
}
