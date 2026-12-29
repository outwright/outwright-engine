// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on a search the commands make.
const (
	// maxSearchTerms is the most From, To and Subject values read.
	maxSearchTerms = 16
	// maxSearchScope is the most accounts or folders a search is narrowed to.
	maxSearchScope = 1_000
)

// MailSearch is a search of the held mail: every condition set must hold, and none set is all
// the mail.
type MailSearch struct {
	// Accounts and Folders narrow it to theirs; none is every one.
	Accounts []model.AccountID
	Folders  []model.FolderID
	// IDs, when any, narrows it to those messages.
	IDs []model.MessageID
	// Text is words that start words of the subject, the sender, the preview or the held body.
	Text string
	// From and Subject are each words that start words of the sender (name or address) or of the
	// subject; a From that is a whole address is the sender's address, any case.
	From, Subject []string
	// To is each a recipient's (To or Cc) whole address, any case, or else a part of a recipient's
	// name or address, any case of A to Z.
	To []string
	// People, when any, keeps the mail of any of these whole addresses, any case, in PeopleRoles
	// (PersonSender, PersonRecipient: To or Cc; 0 is either); a value that is no whole address
	// names no one, so People with none finds nothing.
	People      []string
	PeopleRoles int
	// After keeps mail from it on, Before mail from before it; zero is no bound.
	After, Before time.Time
	// Unread, Flagged and Attachments, when set, keep only mail that is or is not so.
	Unread, Flagged, Attachments *bool
	// Class, when set, keeps only Focused or Other mail.
	Class model.InboxClass
}

// FindMail is a page of the mail search finds, newest first, from the rows older than before
// (the zero cursor starts at the newest), each with how many messages its thread has in its
// account. It reads a page, whatever the mailbox holds (find.go).
func (s *Store) FindMail(ctx context.Context, q MailSearch, before Cursor, limit int) ([]model.MessageRow, error) {
	rows, err := s.findMail(ctx, q, before, limit)
	return rows, wrap("find mail", err)
}

// filters are the search's conditions on message m but its words, its accounts and its folders
// (textMatch, scopeConditions), and their values; its recipients (To) and People only when
// recipients is set, else they are found through the people (recipientSource, peopleSource).
func (q MailSearch) filters(recipients bool) ([]string, []any) {
	var sql []string
	var args []any
	for _, v := range q.From[:min(len(q.From), maxSearchTerms)] {
		if v = strings.TrimSpace(v); wholeAddress(v) {
			sql, args = append(sql, "m.from_key = ?"), append(args, strings.ToLower(truncate(v, maxQueryText)))
		}
	}
	for _, v := range q.To[:min(len(q.To), maxSearchTerms)] {
		if !recipients {
			break
		}
		v = truncate(strings.TrimSpace(v), maxQueryText)
		if wholeAddress(v) {
			// A whole address is that recipient, never a part of another one's.
			sql = append(sql, `(EXISTS (SELECT 1 FROM json_each(m.to_json) j WHERE lower(json_extract(j.value, '$.email')) = ?)
				OR EXISTS (SELECT 1 FROM json_each(m.cc_json) j WHERE lower(json_extract(j.value, '$.email')) = ?))`)
			args = append(args, strings.ToLower(v), strings.ToLower(v))
			continue
		}
		like := "%" + likeEscaped(v) + "%"
		sql = append(sql, `(EXISTS (SELECT 1 FROM json_each(m.to_json) j WHERE json_extract(j.value, '$.name') LIKE ? ESCAPE '\'
			OR json_extract(j.value, '$.email') LIKE ? ESCAPE '\') OR EXISTS (SELECT 1 FROM json_each(m.cc_json) j
			WHERE json_extract(j.value, '$.name') LIKE ? ESCAPE '\' OR json_extract(j.value, '$.email') LIKE ? ESCAPE '\'))`)
		args = append(args, like, like, like, like)
	}
	if keys := q.peopleKeys(); recipients && len(keys) > 0 {
		cond, condArgs := peopleCondition(keys, q.peopleRoles())
		sql, args = append(sql, cond), append(args, condArgs...)
	}
	if !q.After.IsZero() {
		sql, args = append(sql, "m.date >= ?"), append(args, q.After.UnixNano())
	}
	if !q.Before.IsZero() {
		sql, args = append(sql, "m.date < ?"), append(args, q.Before.UnixNano())
	}
	for _, c := range []struct {
		on     *bool
		column string
		is     bool
	}{{q.Unread, "m.is_read", false}, {q.Flagged, "m.is_flagged", true}, {q.Attachments, "m.has_attachment", true}} {
		if c.on != nil {
			sql, args = append(sql, c.column+" = ?"), append(args, *c.on == c.is)
		}
	}
	if q.Class != "" {
		// Focused and Other are the Inbox's: mail in another folder is stored Focused unless sorted.
		sql, args = append(sql, "m.inbox_class = ?", "m.folder IN (SELECT id FROM folder WHERE kind = 'inbox' AND account NOT IN "+hiddenAccounts+")"), append(args, string(q.Class))
	}
	return sql, args
}

// ThreadsOf is the threads of the messages ids, each named in every folder holding it by its first
// message there (as ThreadFirst), each name once and in id order; a message not held is left out.
func (s *Store) ThreadsOf(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// The ids go as one JSON array: however many, never past SQLite's limit on variables.
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT MIN(t.id) AS first FROM message t
		JOIN (SELECT DISTINCT account, thread FROM message WHERE id IN (SELECT value FROM json_each(?))) k
			ON t.account = k.account AND t.thread = k.thread
		GROUP BY t.account, t.thread, t.folder ORDER BY first`, jsonOf(ids))
	if err != nil {
		return nil, wrap("threads of", err)
	}
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, wrap("threads of", err)
		}
		out = append(out, model.MessageID(id))
	}
	return out, wrap("threads of", rows.Err())
}

// ThreadsLeaving is ThreadsOf for messages about to be removed: each of their threads in every
// folder holding it, by its first message there now, and by the first message there that stays
// once they are gone, which names the thread there from then on (none for a folder they empty).
// A removal reads it before it deletes.
func (s *Store) ThreadsLeaving(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	return threadsLeaving(ctx, s.readDB(ctx), ids)
}

// threadsLeaving is ThreadsLeaving read through q, a transaction's or the store's.
func threadsLeaving(ctx context.Context, q execer, ids []model.MessageID) ([]model.MessageID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// The ids go as one JSON array: however many, never past SQLite's limit on variables.
	rows, err := q.QueryContext(ctx, `SELECT MIN(t.id),
		MIN(CASE WHEN t.id NOT IN (SELECT value FROM json_each(?1)) THEN t.id END)
		FROM message t
		JOIN (SELECT DISTINCT account, thread FROM message WHERE id IN (SELECT value FROM json_each(?1))) k
			ON t.account = k.account AND t.thread = k.thread
		GROUP BY t.account, t.thread, t.folder`, jsonOf(ids))
	if err != nil {
		return nil, wrap("threads leaving", err)
	}
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var first, next sql.NullInt64
		if err := rows.Scan(&first, &next); err != nil {
			return nil, wrap("threads leaving", err)
		}
		for _, id := range []sql.NullInt64{first, next} {
			if id.Valid {
				out = append(out, model.MessageID(id.Int64))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("threads leaving", err)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// ThreadFirst is the first message kept of the account's thread in folder, which names the thread
// as it is listed there for as long as it is held (the thread's first message anywhere when folder
// holds none of it); ErrNoSuchMessage when the thread has none. Each is the lowest id, read
// through the thread's index.
func (s *Store) ThreadFirst(ctx context.Context, account model.AccountID, thread model.ThreadID, folder model.FolderID) (model.MessageID, error) {
	var id sql.NullInt64
	if folder != 0 {
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT MIN(id) FROM message WHERE account = ? AND thread = ? AND folder = ?`,
			string(account), string(thread), int64(folder)).Scan(&id)
		if err != nil {
			return 0, wrap("thread first", err)
		}
	}
	if !id.Valid {
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT MIN(id) FROM message WHERE account = ? AND thread = ?`,
			string(account), string(thread)).Scan(&id)
		if err != nil {
			return 0, wrap("thread first", err)
		}
	}
	if !id.Valid {
		return 0, ErrNoSuchMessage
	}
	return model.MessageID(id.Int64), nil
}

// ListedRow is a message as a list shows it, with the first message of its thread in its folder
// (ThreadFirst).
type ListedRow struct {
	Row   model.MessageRow
	First model.MessageID
}

// MessagesByID are the messages of ids held, in the order of ids, each with its thread's count
// (as Message) and first message in its folder (as ThreadFirst): one read of the rows and one of
// their threads for each account, whatever the number of ids.
func (s *Store) MessagesByID(ctx context.Context, ids []model.MessageID) ([]ListedRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+messageColumns+`, 1 FROM message m WHERE m.id IN (SELECT value FROM json_each(?))`,
		jsonOf(ids))
	if err != nil {
		return nil, wrap("messages by id", err)
	}
	held, err := scanMessages(rows, s.seal)
	if err != nil {
		return nil, wrap("messages by id", err)
	}
	threads := map[model.AccountID][]string{}
	for _, m := range held {
		if !slices.Contains(threads[m.Account], string(m.Thread)) {
			threads[m.Account] = append(threads[m.Account], string(m.Thread))
		}
	}
	type key struct {
		account model.AccountID
		thread  model.ThreadID
	}
	type stats struct {
		count, seen int
		first       model.MessageID
		inFolder    map[model.FolderID]model.MessageID
		emails      map[string]bool
	}
	byThread := map[key]*stats{}
	for account, list := range threads {
		if err := s.threadStats(ctx, account, list, func(thread model.ThreadID, id model.MessageID, emailID string, folder model.FolderID) {
			k := key{account, thread}
			st := byThread[k]
			if st == nil {
				st = &stats{inFolder: map[model.FolderID]model.MessageID{}, emails: map[string]bool{}}
				byThread[k] = st
			}
			if st.first == 0 || id < st.first {
				st.first = id
			}
			if f, ok := st.inFolder[folder]; !ok || id < f {
				st.inFolder[folder] = id
			}
			// The count as threadCountOf makes it: of the thread's first maxThread rows, a mail
			// kept in several folders once.
			if st.seen == maxThread {
				return
			}
			st.seen++
			if emailID != "" {
				if st.emails[emailID] {
					return
				}
				st.emails[emailID] = true
			}
			st.count++
		}); err != nil {
			return nil, wrap("messages by id", err)
		}
	}
	byID := make(map[model.MessageID]model.MessageRow, len(held))
	for _, m := range held {
		byID[m.ID] = m
	}
	out := make([]ListedRow, 0, len(held))
	for _, id := range ids {
		m, ok := byID[id]
		if !ok {
			continue
		}
		r := ListedRow{Row: m, First: m.ID}
		if st := byThread[key{m.Account, m.Thread}]; st != nil {
			r.Row.ThreadCount = max(1, st.count)
			r.First = st.first
			if f, ok := st.inFolder[m.Folder]; ok && m.Folder != 0 {
				r.First = f
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// threadStats hands each message of the account's threads to each, by the thread's index.
func (s *Store) threadStats(ctx context.Context, account model.AccountID, threads []string,
	each func(thread model.ThreadID, id model.MessageID, emailID string, folder model.FolderID)) error {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.thread, m.id, m.email_id, m.folder FROM message m
		WHERE m.account = ? AND m.thread IN (SELECT value FROM json_each(?))`, string(account), jsonOf(threads))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			thread, emailID string
			id, folder      int64
		)
		if err := rows.Scan(&thread, &id, &emailID, &folder); err != nil {
			return err
		}
		each(model.ThreadID(thread), model.MessageID(id), emailID, model.FolderID(folder))
	}
	return rows.Err()
}

// wholeAddress is whether v is a whole address (local@domain.tld, no space), not a part of one.
func wholeAddress(v string) bool {
	local, domain, ok := strings.Cut(v, "@")
	return ok && local != "" && !strings.ContainsAny(v, " \t\"") && !strings.Contains(domain, "@") &&
		strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}
