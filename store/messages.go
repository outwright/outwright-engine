// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on what one message keeps.
const (
	// maxAddresses is the most recipients kept in each of To and Cc.
	maxAddresses = 1_000
	// maxReferences is the most Message-IDs a message is kept answering.
	maxReferences = 272
	// maxIndexText is the most bytes of a body's words kept for search.
	maxIndexText = 200_000
	// maxThread is the most messages one thread gives.
	maxThread = 5_000
)

const messageColumns = `m.id, m.account, m.folder, m.uid, m.thread, m.from_name, m.from_email, m.to_json, m.cc_json,
	m.subject, m.preview, m.date, m.is_read, m.is_flagged, m.has_attachment, m.is_invitation, m.inbox_class,
	m.message_id_header, m.not_sent, m.is_protected, m.is_decrypted, m.sealed_subject, m.sealed_preview, m.is_phishing,
	m.size, m.keywords, (m.body IS NOT NULL)`

// oneCopyCondition (oneCopy) keeps one row of a mail the server keeps in several folders (the same
// email_id): the copy outside the archive (Gmail's All Mail), else the first kept. Rows without an
// id all stay. "o.email_id != ”" lets SQLite use message_email_id. The store keeps its answer on
// write (extra_copy, people.go); a read asks it only until the copies are filled.
const oneCopyCondition = `NOT EXISTS (SELECT 1 FROM message o JOIN folder fo ON fo.id = o.folder
		JOIN folder fm ON fm.id = m.folder
		WHERE m.email_id != '' AND o.email_id != '' AND o.account = m.account AND o.email_id = m.email_id
		AND o.id != m.id
		AND ((fo.kind != 'archive') > (fm.kind != 'archive')
			OR ((fo.kind != 'archive') = (fm.kind != 'archive') AND o.id < m.id)))`

// storedAddress is an address as the store keeps it, in JSON.
type storedAddress struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

func encodeAddresses(list []model.Address) string {
	stored := make([]storedAddress, 0, min(len(list), maxAddresses))
	for _, a := range list[:min(len(list), maxAddresses)] {
		stored = append(stored, storedAddress(a))
	}
	b, err := json.Marshal(stored)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeAddresses(data string) []model.Address {
	var stored []storedAddress
	if json.Unmarshal([]byte(data), &stored) != nil {
		return nil
	}
	out := make([]model.Address, 0, min(len(stored), maxAddresses))
	for _, a := range stored[:min(len(stored), maxAddresses)] {
		out = append(out, model.Address(a))
	}
	return out
}

// peopleKey is the recipients' lowercase addresses, each between spaces, for finding a person's mail.
func peopleKey(to, cc []model.Address) string {
	var b strings.Builder
	b.WriteByte(' ')
	for _, list := range [][]model.Address{to[:min(len(to), maxAddresses)], cc[:min(len(cc), maxAddresses)]} {
		for _, a := range list {
			b.WriteString(strings.ToLower(a.Email))
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// scanMessage reads a row of messageColumns and a thread count; a value the store never writes
// reads as its default.
func scanMessage(r scanner, x Sealer) (model.MessageRow, error) {
	var (
		m                                       model.MessageRow
		id, folder, uid, date, count            int64
		account, thread, toJSON, ccJSON, class  string
		read, flagged, attachment, invitation   int64
		protected, decrypted, phishing, hasBody int64
		header, notSent                         sql.NullString
		sealedSubject, sealedPreview            []byte
		size                                    int64
		keywords                                string
	)
	err := r.Scan(&id, &account, &folder, &uid, &thread, &m.From.Name, &m.From.Email, &toJSON, &ccJSON,
		&m.Subject, &m.Preview, &date, &read, &flagged, &attachment, &invitation, &class,
		&header, &notSent, &protected, &decrypted, &sealedSubject, &sealedPreview, &phishing, &size, &keywords, &hasBody, &count)
	if err != nil {
		return model.MessageRow{}, err
	}
	// What is kept encrypted reads as it was written; one that cannot be opened is missing.
	if x != nil && sealedSubject != nil {
		if plain, ok := x.Open(id, sealedSubject); ok {
			m.Subject = string(plain)
		}
	}
	if x != nil && sealedPreview != nil {
		if plain, ok := x.Open(id, sealedPreview); ok {
			m.Preview = string(plain)
		}
	}
	m.ID, m.Account, m.Folder, m.Thread = model.MessageID(id), model.AccountID(account), model.FolderID(folder), model.ThreadID(thread)
	m.UID = uint32Of(uid)
	m.To, m.Cc = decodeAddresses(toJSON), decodeAddresses(ccJSON)
	m.Date = time.Unix(0, date).UTC()
	m.IsRead, m.IsFlagged, m.HasAttachment, m.IsInvitation = read != 0, flagged != 0, attachment != 0, invitation != 0
	m.IsPhishing = phishing != 0
	m.InboxClass = model.InboxClass(class)
	if m.InboxClass != model.InboxFocused && m.InboxClass != model.InboxOther {
		m.InboxClass = model.InboxFocused
	}
	m.MessageIDHeader = header.String
	if r := model.SendRefusal(notSent.String); r.Valid() {
		m.NotSent = r
	}
	m.IsProtected, m.IsDecrypted, m.HasBody = protected != 0, decrypted != 0, hasBody != 0
	m.ThreadCount = int(max(1, count))
	m.Size = int(max(0, min(size, int64(math.MaxInt32))))
	m.Keywords = decodeKeywords(keywords)
	return m, nil
}

func scanMessages(rows *sql.Rows, x Sealer) ([]model.MessageRow, error) {
	defer rows.Close()
	var out []model.MessageRow
	for rows.Next() {
		m, err := scanMessage(rows, x)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpsertMessages stores rows read from the server into folder, under the folder's account, and
// returns their ids in the order given. A row is matched to a stored one of the account by its id
// when that exists, else by its uid in the folder, else to an unnumbered row of the folder with its
// Message-ID (a move's placeholder); else it is added. A stored body is kept, an invitation is
// never lowered by headers alone, and a protected row keeps its subject, preview and thread.
func (s *Store) UpsertMessages(ctx context.Context, folder model.FolderID, rows []model.MessageRow) ([]model.MessageID, error) {
	return s.upsertInGroups(ctx, "upsert messages", folder, len(rows),
		func(tx execer, account string, i int, joins *threadJoins) (int64, error) {
			r := rows[i]
			r.Account, r.Folder = model.AccountID(account), folder
			return upsertRow(ctx, tx, r, joins)
		})
}

// upsertInGroups writes n rows of a folder, one(i) each, in groups (inGroups), then joins the
// threads they join (joinThreads), and answers their ids in order. A group that fails ends it with
// nothing answered: what the groups before it wrote stays, and writing them again joins their
// threads then.
func (s *Store) upsertInGroups(ctx context.Context, op string, folder model.FolderID, n int,
	one func(tx execer, account string, i int, joins *threadJoins) (int64, error)) ([]model.MessageID, error) {
	ids := make([]model.MessageID, 0, n)
	joins := &threadJoins{}
	err := s.inGroups(ctx, op, n, func(tx execer, from, to int) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account FROM folder WHERE id = ?`, int64(folder)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchFolder
		}
		if err != nil {
			return err
		}
		if err := stillMailbox(ctx, tx, account); err != nil {
			return err
		}
		for i := from; i < to; i++ {
			id, err := one(tx, account, i, joins)
			if err != nil {
				return err
			}
			ids = append(ids, model.MessageID(id))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := s.joinThreads(ctx, joins); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		s.grew(slices.Max(ids))
	}
	return ids, nil
}

// stillMailbox refuses, in the transaction that writes, work (ctx, model.WithMailbox) on a mailbox
// the account no longer signs in to: ChangeAccount drops the old mailbox's mail and changes the
// account in a transaction of its own, so a write that checks here either comes before it (and is
// dropped with the rest) or is refused.
func stillMailbox(ctx context.Context, tx execer, account string) error {
	want, ok := model.MailboxOf(ctx)
	if !ok {
		return nil
	}
	var data string
	err := tx.QueryRowContext(ctx, `SELECT data FROM account WHERE id = ?`, account).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchFolder
	}
	if err != nil {
		return err
	}
	if now, ok := decodeAccount(data); !ok || !model.SameMailbox(now, want) {
		return ErrNoSuchFolder
	}
	return nil
}

// upsertRow is UpsertMessages of one row whose account and folder are set; the threads it joins
// are joined in tx, or kept in joins to be joined after when joins is given.
func upsertRow(ctx context.Context, tx execer, r model.MessageRow, joins *threadJoins) (int64, error) {
	id, err := storeRow(ctx, tx, r)
	if err != nil {
		return 0, err
	}
	if err := indexRow(ctx, tx, id, nil, r.AwaitsBody); err != nil {
		return 0, err
	}
	return id, keepReferences(ctx, tx, id, r, joins)
}

func matchRow(ctx context.Context, tx execer, r model.MessageRow) (int64, bool, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM message WHERE id = ? AND account = ?`, int64(r.ID), string(r.Account)).Scan(&id)
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return id, err == nil, err
	}
	if r.UID > 0 {
		err = tx.QueryRowContext(ctx, `SELECT id FROM message WHERE `+byFolderUID, int64(r.Folder), int64(r.UID)).Scan(&id)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return id, err == nil, err
		}
	}
	if r.MessageIDHeader == "" {
		return 0, false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM message WHERE folder = ? AND uid = 0 AND message_id_header = ? LIMIT 1`,
		int64(r.Folder), r.MessageIDHeader).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// maxHeader bounds the header block kept of a message.
const maxHeader = 256 << 10

// headerOf is the header block as kept: nil (the one held stays) for none, cut at maxHeader.
func headerOf(h []byte) []byte {
	if len(h) == 0 {
		return nil
	}
	return h[:min(len(h), maxHeader)]
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func storeRow(ctx context.Context, tx execer, r model.MessageRow) (int64, error) {
	existing, found, err := matchRow(ctx, tx, r)
	if err != nil {
		return 0, err
	}
	kind, err := sealing(ctx, tx, existing, &r, nil)
	if err != nil {
		return 0, err
	}
	subject, preview := r.Subject, r.Preview
	switch {
	case kind == sealReceived && !r.IsDecrypted:
		// The server's outer subject, which hides nothing, is what the row shows when its stored
		// values cannot be opened.
		r.Preview = ""
	case kind != sealNone:
		// Kept encrypted below, never written plain.
		r.Subject, r.Preview = "", ""
	}
	class := r.InboxClass
	if class != model.InboxOther {
		class = model.InboxFocused
	}
	values := []any{
		string(r.Account), int64(r.Folder), int64(r.UID), string(r.Thread), r.From.Name, r.From.Email,
		strings.ToLower(r.From.Email), encodeAddresses(r.To), encodeAddresses(r.Cc), peopleKey(r.To, r.Cc),
		r.Subject, r.Preview, r.Date.UnixNano(), r.IsRead, r.IsFlagged, r.HasAttachment, r.IsInvitation,
		string(class), nullable(r.MessageIDHeader), r.IsProtected, r.IsPhishing, max(0, r.Size),
	}
	header := headerOf(r.Header)
	if found {
		// The uid goes to this row: another row stored for it meanwhile goes.
		if r.UID > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE `+byFolderUID+` AND id != ?`,
				int64(r.Folder), int64(r.UID), existing); err != nil {
				return 0, err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE message SET account = ?, folder = ?, uid = ?,
			thread = CASE WHEN is_protected = 1 THEN thread ELSE ? END, from_name = ?, from_email = ?, from_key = ?,
			to_json = ?, cc_json = ?, people_key = ?,
			subject = CASE WHEN is_protected = 1 AND subject != '' THEN subject ELSE ? END,
			preview = CASE WHEN is_protected = 1 THEN preview ELSE ? END, date = ?, is_read = ?, is_flagged = ?,
			has_attachment = CASE WHEN is_protected = 1 AND body IS NOT NULL THEN has_attachment ELSE ? END,
			is_invitation = MAX(is_invitation, ?), inbox_class = ?, message_id_header = ?,
			is_protected = MAX(is_protected, ?), is_phishing = ?, size = CASE WHEN ? > 0 THEN ? ELSE size END
			WHERE id = ?`, append(slices.Clone(values[:len(values)-1]), max(0, r.Size), max(0, r.Size), existing)...)
		if err != nil {
			return 0, err
		}
		if header != nil {
			if err := putHeader(ctx, tx, existing, header); err != nil {
				return 0, err
			}
		}
		if err := sealStored(ctx, tx, existing, kind, false, subject, preview); err != nil {
			return 0, err
		}
		return existing, keepEmailID(ctx, tx, existing, r.EmailID)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO message (account, folder, uid, thread, from_name, from_email, from_key,
		to_json, cc_json, people_key, subject, preview, date, is_read, is_flagged, has_attachment, is_invitation,
		inbox_class, message_id_header, is_protected, is_phishing, size)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, values...)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if header != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_body (id, header) VALUES (?, ?)`, id, header); err != nil {
			return 0, err
		}
	}
	if err := sealStored(ctx, tx, id, kind, true, subject, preview); err != nil {
		return 0, err
	}
	return id, keepEmailID(ctx, tx, id, r.EmailID)
}

// sealStored keeps encrypted the subject and preview storeRow was given for a row kept so. A row
// already protected keeps what it holds, as its plain subject and preview always did: the server's
// outer headers never overwrite it. A row now held plain loses what it held encrypted.
func sealStored(ctx context.Context, tx execer, id int64, kind sealKind, inserted bool, subject, preview string) error {
	x, draft := sealerOf(tx)
	if x == nil {
		return nil
	}
	if kind == sealNone {
		if draft != nil && !inserted {
			// KeepDraft's draft, plain now: it shows what was written, whatever the server held.
			if _, err := tx.ExecContext(ctx, `UPDATE message SET subject = ?, preview = ?, is_protected = 0, is_decrypted = 0
				WHERE id = ?`, subject, preview, id); err != nil {
				return err
			}
		}
		return clearSealed(ctx, tx, id)
	}
	if kind == sealReceived && !inserted {
		return nil // what it holds stays: the server's outer headers never overwrite it
	}
	if !inserted && draft == nil {
		var protected bool
		if err := tx.QueryRowContext(ctx, `SELECT is_protected FROM message WHERE id = ?`, id).Scan(&protected); err != nil {
			return err
		}
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT sealed_subject IS NOT NULL FROM message WHERE id = ?`, id).Scan(&held); err != nil {
			return err
		}
		if protected && held {
			return nil
		}
	}
	if kind == sealReceived && inserted {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET is_protected = 1, is_decrypted = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return keepSealed(ctx, tx, id, &subject, &preview, nil)
}

// keepEmailID keeps the row's id across folders, when the server gave one; one it had stays when
// none is given.
func keepEmailID(ctx context.Context, tx execer, id int64, emailID string) error {
	if emailID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET email_id = ? WHERE id = ?`, emailID, id)
	return err
}

// keepReferences keeps what the row answers, joins the row's thread to that of a stored message it
// answers (its thread was chosen before its batch was written, so it can be one gathered since),
// then gathers into its thread every thread holding an answer to it (a reply that arrived first
// started one alone). With joins, the threads are not joined in tx but kept there, to be joined
// after in groups (joinThreads): a thread can hold thousands of messages.
func keepReferences(ctx context.Context, tx execer, id int64, r model.MessageRow, joins *threadJoins) error {
	account := string(r.Account)
	if len(r.References) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_ref WHERE message = ?`, id); err != nil {
			return err
		}
		for _, ref := range r.References[:min(len(r.References), maxReferences)] {
			if ref == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO message_ref (message, account, ref) VALUES (?, ?, ?)`,
				id, account, ref); err != nil {
				return err
			}
		}
		if joins != nil {
			answered, err := joinAnswered(ctx, tx, id, account, joins)
			if err != nil {
				return err
			}
			if answered != "" {
				r.Thread = model.ThreadID(answered)
			}
		} else {
			var own, answered string
			err := tx.QueryRowContext(ctx, `SELECT self.thread, m.thread FROM message self
				JOIN message_ref r ON r.message = self.id
				JOIN message m ON m.account = r.account AND m.message_id_header = r.ref
				WHERE self.id = ? AND m.thread != self.thread LIMIT 1`, id).Scan(&own, &answered)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return err
			default:
				if _, err := tx.ExecContext(ctx, `UPDATE message SET thread = ? WHERE account = ? AND thread = ?`,
					answered, account, own); err != nil {
					return err
				}
				r.Thread = model.ThreadID(answered)
			}
		}
	}
	if r.MessageIDHeader == "" {
		return nil
	}
	if joins != nil {
		return joinAnswers(ctx, tx, account, string(r.Thread), r.MessageIDHeader, joins)
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET thread = ? WHERE account = ? AND thread != ? AND thread IN (
		SELECT m.thread FROM message_ref r JOIN message m ON m.id = r.message WHERE r.account = ? AND r.ref = ?)`,
		string(r.Thread), account, string(r.Thread), account, r.MessageIDHeader)
	return err
}

// maxJoinsMet bounds the threads one message's references are looked up in.
const maxJoinsMet = 1000

// joinAnswered is keepReferences' first join kept in joins: the message's thread into that of a
// message it answers, as the threads stand once the joins kept so far are made; the thread it
// joins ("" for none).
func joinAnswered(ctx context.Context, tx execer, id int64, account string, joins *threadJoins) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT self.thread, m.thread FROM message self
		JOIN message_ref r ON r.message = self.id
		JOIN message m ON m.account = r.account AND m.message_id_header = r.ref
		WHERE self.id = ? LIMIT ?`, id, maxJoinsMet)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var own, answered string
		if err := rows.Scan(&own, &answered); err != nil {
			return "", err
		}
		own, answered = joins.root(account, own), joins.root(account, answered)
		if own != answered {
			joins.join(account, own, answered)
			return answered, rows.Err()
		}
	}
	return "", rows.Err()
}

// joinAnswers is keepReferences' second join kept in joins: every thread holding an answer to the
// Message-ID header into thread, as the threads stand once the joins kept so far are made.
func joinAnswers(ctx context.Context, tx execer, account, thread, header string, joins *threadJoins) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.thread FROM message_ref r JOIN message m ON m.id = r.message
		WHERE r.account = ? AND r.ref = ? LIMIT ?`, account, header, maxJoinsMet)
	if err != nil {
		return err
	}
	var met []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		met = append(met, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range met {
		joins.join(account, t, thread)
	}
	return nil
}

// threadKey is a thread of an account.
type threadKey struct{ account, thread string }

// threadJoin is a thread of an account joined into another.
type threadJoin struct{ account, from, to string }

// threadJoins are the threads a write joined, in the order it joined them, kept to be joined
// after it (joinThreads); into is where each thread joined went, so a later row of the write sees
// the threads as they will stand.
type threadJoins struct {
	into map[threadKey]string
	list []threadJoin
}

// root is the thread the thread is in once the joins kept are made.
func (j *threadJoins) root(account, thread string) string {
	for range len(j.into) + 1 {
		next, joined := j.into[threadKey{account, thread}]
		if !joined {
			break
		}
		thread = next
	}
	return thread
}

// join keeps that the thread from joins the thread to.
func (j *threadJoins) join(account, from, to string) {
	from, to = j.root(account, from), j.root(account, to)
	if from == to {
		return
	}
	if j.into == nil {
		j.into = map[threadKey]string{}
	}
	j.into[threadKey{account, from}] = to
	j.list = append(j.list, threadJoin{account: account, from: from, to: to})
}

// maxJoinRounds bounds the reads of one thread's messages a join takes.
const maxJoinRounds = 100

// joinThreads makes the joins kept, in order: each thread's messages go into the thread it joined,
// in groups (inGroups), message by message, so a stop between groups leaves the thread in two, as
// it was before the write.
func (s *Store) joinThreads(ctx context.Context, joins *threadJoins) error {
	for _, j := range joins.list {
		for range maxJoinRounds {
			ids, err := messageIDs(ctx, s.readDB(ctx), `SELECT id FROM message WHERE account = ? AND thread = ? LIMIT ?`,
				j.account, j.from, maxRows)
			if err != nil {
				return wrap("merge threads", err)
			}
			if len(ids) == 0 {
				break
			}
			err = s.inGroups(ctx, "merge threads", len(ids), func(tx execer, from, to int) error {
				_, err := tx.ExecContext(ctx, `UPDATE message SET thread = ? WHERE id IN (SELECT value FROM json_each(?))
					AND account = ? AND thread = ?`, j.to, jsonOf(ids[from:to]), j.account, j.from)
				return err
			})
			if err != nil {
				return err
			}
			if len(ids) < maxRows {
				break
			}
		}
	}
	return nil
}

// reindex rewrites a message's search entry: with bodyText when given, else keeping the body
// words it has (indexRow).
func reindex(ctx context.Context, tx execer, id int64, bodyText *string) error {
	return indexRow(ctx, tx, id, bodyText, false)
}

// indexRow keeps a message's search entry (#237): a message in Junk has none (never searched); a
// message on its way in (awaits: the sync fetches its body ahead) or holding a body whose words are
// not indexed yet has none until bodyText is given (its body is kept, or IndexBodies); every other
// message has one, of what is stored. A message given its body while it has none is indexed whole
// with one INSERT, so nothing is deleted from the index (a secure delete, which seeks every word's
// list): the cost a message fetched ahead pays once. bodyText nil keeps the body words an entry
// has.
func indexRow(ctx context.Context, tx execer, id int64, bodyText *string, awaits bool) error {
	var indexed, junk, held bool
	err := tx.QueryRowContext(ctx, `SELECT m.indexed, COALESCE(f.kind = 'junk', 0), m.body IS NOT NULL
		FROM message m LEFT JOIN folder f ON f.id = m.folder WHERE m.id = ?`, id).Scan(&indexed, &junk, &held)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case junk:
		if indexed {
			return unindex(ctx, tx, id)
		}
		return nil
	case bodyText == nil && !indexed && (awaits || held):
		return nil
	}
	if kind, err := sealing(ctx, tx, id, nil, nil); err != nil || kind != sealNone {
		if err != nil {
			return err
		}
		return reindexSealed(ctx, tx, id, bodyText)
	}
	var subject, name, email, preview string
	err = tx.QueryRowContext(ctx, `SELECT subject, from_name, from_email, preview FROM message WHERE id = ?`, id).
		Scan(&subject, &name, &email, &preview)
	if err != nil {
		return err
	}
	if bodyText == nil && indexed {
		res, err := tx.ExecContext(ctx, `UPDATE message_fts SET subject = ?, sender_name = ?, sender_address = ?, preview = ?
			WHERE rowid = ?`, subject, name, email, preview, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
	}
	body := ""
	if bodyText != nil {
		body = truncate(*bodyText, maxIndexText)
	}
	if indexed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM message_fts WHERE rowid = ?`, id); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO message_fts (rowid, subject, sender_name, sender_address, preview, body)
		VALUES (?, ?, ?, ?, ?, ?)`, id, subject, name, email, preview, body); err != nil {
		return err
	}
	return markIndexed(ctx, tx, id, indexed)
}

// markIndexed keeps that the message has its search entry, unless it had.
func markIndexed(ctx context.Context, tx execer, id int64, was bool) error {
	if was {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET indexed = 1 WHERE id = ?`, id)
	return err
}

// unindex takes the message's search entry out (its words overwritten, as every removal).
func unindex(ctx context.Context, tx execer, id int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET indexed = 0 WHERE id = ?`, id)
	return err
}

// truncate is s cut to at most n bytes, at a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// numberTaken deletes the row other than message ?1 its folder holds numbered ?2 (uid > 0, so
// through the folder's uid index).
const numberTaken = `DELETE FROM message WHERE id IN (
	SELECT o.id FROM message o JOIN message m ON m.id = ?1
	WHERE o.folder = m.folder AND o.uid > 0 AND o.uid = ?2 AND o.id != m.id)`

// number gives the message uid. A row stored meanwhile for that uid in its folder goes: this one is
// what queued changes, an open message and its fetched body point at.
func number(ctx context.Context, tx execer, message int64, uid int64) error {
	if uid > 0 {
		if _, err := tx.ExecContext(ctx, numberTaken, message, uid); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET uid = ? WHERE id = ?`, uid, message)
	return err
}

// BodyFacts are what reading a whole message found, worked out by the caller before the store
// keeps it.
type BodyFacts struct {
	// IndexText is the body's words for search.
	IndexText string
	// Read: the body could be read, so HasAttachment and IsInvitation are known from it.
	Read          bool
	HasAttachment bool
	IsInvitation  bool
	// Protected: the message was protected from readers on the way.
	Protected bool
	// Decrypted: a protected message that was opened; Subject and Preview are then the inner
	// message's, kept only here. A protected one not opened shows no preview.
	Decrypted        bool
	Subject, Preview string
	// RefreshPreview: the row's preview is Preview, made from the whole body, in place of the one
	// made at sync from its start.
	RefreshPreview bool
}

// SetBody keeps the raw message, marks the row as having a body, and refreshes from facts its
// search entry, attachments, invitation, protection and preview.
func (s *Store) SetBody(ctx context.Context, message model.MessageID, raw []byte, facts BodyFacts) error {
	return s.write(ctx, "set body", func(tx execer) error { return setBody(ctx, tx, message, raw, facts) })
}

func setBody(ctx context.Context, tx execer, message model.MessageID, raw []byte, facts BodyFacts) error {
	if raw == nil {
		raw = []byte{}
	}
	kind, err := sealing(ctx, tx, int64(message), nil, &facts)
	if err != nil {
		return err
	}
	if kind != sealNone {
		return setSealedBody(ctx, tx, message, raw, facts, kind)
	}
	if x, _ := sealerOf(tx); x != nil {
		if err := clearSealed(ctx, tx, int64(message)); err != nil {
			return err
		}
	}
	if err := putBody(ctx, tx, int64(message), raw); err != nil {
		return err
	}
	// The whole body held, the parts shown before it are let go of.
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_part WHERE message = ?`, int64(message)); err != nil {
		return err
	}
	if facts.Read {
		// The whole body knows what the headers alone could not: an invitation in a multipart.
		if _, err := tx.ExecContext(ctx, `UPDATE message SET has_attachment = ?, is_invitation = ? WHERE id = ?`,
			facts.HasAttachment && (!facts.Protected || facts.Decrypted), facts.IsInvitation, int64(message)); err != nil {
			return err
		}
	}
	if facts.Read && facts.RefreshPreview && !facts.Protected {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET preview = ? WHERE id = ?`, facts.Preview, int64(message)); err != nil {
			return err
		}
	}
	if facts.Protected {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET is_protected = 1, is_decrypted = ? WHERE id = ?`,
			facts.Decrypted, int64(message)); err != nil {
			return err
		}
		if facts.Decrypted {
			_, err = tx.ExecContext(ctx, `UPDATE message SET subject = ?, preview = ? WHERE id = ?`, facts.Subject, facts.Preview, int64(message))
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE message SET preview = '' WHERE id = ?`, int64(message))
		}
		if err != nil {
			return err
		}
	}
	return reindex(ctx, tx, int64(message), &facts.IndexText)
}

// BodyWrite is one body of a group SetBodies writes.
type BodyWrite struct {
	ID    model.MessageID
	Raw   []byte
	Facts BodyFacts
}

// maxBodyGroup bounds the bodies one SetBodies writes.
const maxBodyGroup = 200

// groupSlice is about how long one transaction of a group of bodies runs before it commits and
// lets the writes waiting meanwhile go first: a big group on a big store takes seconds. Half of
// maxHold, so the body that ends a slice still ends it within the bound.
var groupSlice = maxHold / 2

// SetBodies keeps a group of bodies fetched ahead, each as SetBody keeps one, and each also as the
// body of its twins (the same mail in another folder, held without one). It is written after every
// other write waiting, in transactions of about groupSlice each, so the owner's own changes wait
// for one of those at most. A message gone meanwhile, or held meanwhile, is passed over.
func (s *Store) SetBodies(ctx context.Context, ws []BodyWrite) error {
	_, err := s.SetBodiesWritten(ctx, ws)
	return err
}

// SetBodiesWritten is SetBodies, answering for each write, in ws's order, the messages it gave
// the body: the message first, then its twins; none for one passed over. When a transaction past
// the first fails (its ctx ended while it waited), what the ones before it wrote is answered with
// the error.
func (s *Store) SetBodiesWritten(ctx context.Context, ws []BodyWrite) ([][]model.MessageID, error) {
	if len(ws) > maxBodyGroup {
		ws = ws[:maxBodyGroup]
	}
	written := make([][]model.MessageID, len(ws))
	for next := 0; next < len(ws); {
		var got [][]model.MessageID
		from := next
		err := s.writeGroup(ctx, "set bodies", func(tx execer) error {
			started := s.now()
			got = make([][]model.MessageID, 0, len(ws)-from)
			for i := from; i < len(ws); i++ {
				if i > from && s.now().Sub(started) >= groupSlice {
					break
				}
				ids, err := setGroupBody(ctx, tx, ws[i])
				if err != nil {
					return err
				}
				got = append(got, ids)
			}
			return nil
		})
		if err != nil {
			if from == 0 {
				return nil, err
			}
			return written, err
		}
		copy(written[from:], got)
		next = from + len(got)
	}
	return written, nil
}

// setGroupBody keeps one body of a group, and gives it to its twins; the messages it gave it, none
// for one gone or held meanwhile.
func setGroupBody(ctx context.Context, tx execer, w BodyWrite) ([]model.MessageID, error) {
	// One held meanwhile (the owner opened it) keeps what the open kept.
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT body IS NOT NULL FROM message WHERE id = ?`, int64(w.ID)).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) || err == nil && held {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	err = setBody(ctx, tx, w.ID, w.Raw, w.Facts)
	if errors.Is(err, ErrNoSuchMessage) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := []model.MessageID{w.ID}
	twins, err := messageIDs(ctx, tx, `SELECT t.id FROM message m JOIN message t
		ON t.account = m.account AND t.email_id = m.email_id AND t.id != m.id
		WHERE m.id = ? AND m.email_id != '' AND t.email_id != '' AND t.body IS NULL ORDER BY t.id LIMIT ?`,
		int64(w.ID), maxTwins)
	if err != nil {
		return nil, err
	}
	for _, t := range twins {
		if err := setBody(ctx, tx, t, w.Raw, w.Facts); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// Header is the header block the message came with, nil when none was kept.
func (s *Store) Header(ctx context.Context, message model.MessageID) ([]byte, error) {
	header, err := heldHeader(ctx, s.readDB(ctx), int64(message))
	if errors.Is(err, ErrNoSuchMessage) {
		return nil, ErrNoSuchMessage
	}
	return header, wrap("header", err)
}

// setSealedBody is setBody of a row kept encrypted: a draft's body is stored encrypted, a
// received message's (ciphertext) as it came, and what was decrypted encrypted.
func setSealedBody(ctx context.Context, tx execer, message model.MessageID, raw []byte, facts BodyFacts, kind sealKind) error {
	id := int64(message)
	kept := raw
	if kind == sealDraft {
		kept = []byte{}
	}
	if err := putBody(ctx, tx, id, kept); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET preview = '' WHERE id = ?`, id); err != nil {
		return err
	}
	// The whole body held, the parts shown before it are let go of.
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_part WHERE message = ?`, id); err != nil {
		return err
	}
	if kind == sealDraft {
		if err := keepSealed(ctx, tx, id, nil, nil, raw); err != nil {
			return err
		}
	}
	if facts.Read {
		if _, err := tx.ExecContext(ctx, `UPDATE message SET has_attachment = ?, is_invitation = ? WHERE id = ?`,
			facts.HasAttachment && (!facts.Protected || facts.Decrypted), facts.IsInvitation, id); err != nil {
			return err
		}
	}
	switch {
	case facts.Protected:
		if _, err := tx.ExecContext(ctx, `UPDATE message SET is_protected = 1, is_decrypted = MAX(is_decrypted, ?) WHERE id = ?`,
			facts.Decrypted, id); err != nil {
			return err
		}
		if facts.Decrypted {
			if err := keepSealed(ctx, tx, id, &facts.Subject, &facts.Preview, nil); err != nil {
				return err
			}
		}
	case facts.Read && facts.RefreshPreview:
		if err := keepSealed(ctx, tx, id, nil, &facts.Preview, nil); err != nil {
			return err
		}
	}
	return reindex(ctx, tx, id, &facts.IndexText)
}

// Body is the raw message held, nil when none is.
func (s *Store) Body(ctx context.Context, message model.MessageID) ([]byte, error) {
	held, err := bodyOf(ctx, s.readDB(ctx), int64(message))
	if errors.Is(err, ErrNoSuchMessage) {
		return nil, ErrNoSuchMessage
	}
	body, sealed := held.body, held.sealed
	if err != nil || sealed == nil {
		return body, wrap("body", err)
	}
	// A draft kept encrypted; one that cannot be opened says why, so a queued send waits for the
	// key or tells the owner, never goes as nothing.
	if s.seal == nil {
		return nil, wrap("body", ErrSealedLocked)
	}
	plain, ok := s.seal.Open(int64(message), sealed)
	if !ok {
		if k, loads := s.seal.(keyLoading); loads && !k.KeyLoaded() {
			return nil, wrap("body", ErrSealedLocked)
		}
		return nil, wrap("body", ErrSealedLost)
	}
	return plain, nil
}

// Message is one message, ThreadCount the messages its thread has in its account (a mail kept in
// several folders once); ErrNoSuchMessage when there is none.
func (s *Store) Message(ctx context.Context, id model.MessageID) (model.MessageRow, error) {
	m, err := scanMessage(s.readDB(ctx).QueryRowContext(ctx, `SELECT `+messageColumns+`, 1 FROM message m WHERE m.id = ?`, int64(id)), s.seal)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MessageRow{}, ErrNoSuchMessage
	}
	if err != nil {
		return model.MessageRow{}, wrap("message", err)
	}
	n, err := s.threadCountOf(ctx, m.Account, m.Thread)
	if err != nil {
		return model.MessageRow{}, wrap("message", err)
	}
	m.ThreadCount = n
	return m, nil
}

// threadCountOf is how many messages the account's thread has, a mail the server keeps in several
// folders (one email_id) counted once: its rows read through the thread's index, at most
// maxThread of them.
func (s *Store) threadCountOf(ctx context.Context, account model.AccountID, thread model.ThreadID) (int, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, email_id FROM message WHERE account = ? AND thread = ? LIMIT ?`,
		string(account), string(thread), maxThread)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	n := 0
	for rows.Next() {
		var id int64
		var emailID string
		if err := rows.Scan(&id, &emailID); err != nil {
			return 0, err
		}
		if emailID != "" {
			if seen[emailID] {
				continue
			}
			seen[emailID] = true
		}
		n++
	}
	return max(1, n), rows.Err()
}

// Thread is the account's messages of a thread, oldest first: of a mail kept in several folders
// (one email_id) the copy in folder (the one it is opened from; 0 for none), else the one outside
// the archive, else the first kept (oneCopy's rule with the folder first), chosen among the thread's copies.
// The thread's rows are read through its index, the copies chosen here.
func (s *Store) Thread(ctx context.Context, account model.AccountID, thread model.ThreadID, folder model.FolderID) ([]model.MessageRow, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, m.email_id, m.folder, f.kind = 'archive' FROM message m
		JOIN folder f ON f.id = m.folder WHERE m.account = ? AND m.thread = ? ORDER BY m.date ASC, m.id ASC LIMIT ?`,
		string(account), string(thread), maxThread)
	if err != nil {
		return nil, wrap("thread", err)
	}
	type copyOf struct {
		id, folder int64
		archived   bool
	}
	// before is whether copy a is kept before b: the one in folder, then outside the archive,
	// then the lower id.
	before := func(a, b copyOf) bool {
		aIn, bIn := folder != 0 && a.folder == int64(folder), folder != 0 && b.folder == int64(folder)
		switch {
		case aIn != bIn:
			return aIn
		case a.archived != b.archived:
			return !a.archived
		}
		return a.id < b.id
	}
	var order []int64
	kept := map[string]copyOf{}
	for rows.Next() {
		var c copyOf
		var emailID string
		if err := rows.Scan(&c.id, &emailID, &c.folder, &c.archived); err != nil {
			rows.Close()
			return nil, wrap("thread", err)
		}
		if emailID == "" {
			order = append(order, c.id)
			continue
		}
		if held, ok := kept[emailID]; !ok || before(c, held) {
			kept[emailID] = c
		}
		order = append(order, -c.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrap("thread", err)
	}
	keep := map[int64]bool{}
	for _, c := range kept {
		keep[c.id] = true
	}
	// At most maxThread ids: within SQLite's limit on variables.
	ids := make([]any, 0, len(order))
	for _, id := range order {
		if id > 0 || keep[-id] {
			ids = append(ids, max(id, -id))
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	found, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+messageColumns+`, ? FROM message m WHERE m.id IN (`+placeholders(len(ids))+`)
		ORDER BY m.date ASC, m.id ASC`, append([]any{len(ids)}, ids...)...)
	if err != nil {
		return nil, wrap("thread", err)
	}
	out, err := scanMessages(found, s.seal)
	return out, wrap("thread", err)
}

// ThreadOf is the thread a stored message of the account with this Message-ID belongs to.
func (s *Store) ThreadOf(ctx context.Context, account model.AccountID, messageIDHeader string) (model.ThreadID, bool, error) {
	var thread string
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT thread FROM message WHERE account = ? AND message_id_header = ? LIMIT 1`,
		string(account), messageIDHeader).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("thread of", err)
	}
	return model.ThreadID(thread), true, nil
}

// MessageWithHeader is a stored message of the account with this Message-ID; false when none is.
func (s *Store) MessageWithHeader(ctx context.Context, account model.AccountID, messageIDHeader string) (model.MessageRow, bool, error) {
	var id int64
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT id FROM message WHERE account = ? AND message_id_header = ? LIMIT 1`,
		string(account), messageIDHeader).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return model.MessageRow{}, false, nil
	}
	if err != nil {
		return model.MessageRow{}, false, wrap("message with header", err)
	}
	m, err := s.Message(ctx, model.MessageID(id))
	if errors.Is(err, ErrNoSuchMessage) {
		return model.MessageRow{}, false, nil
	}
	return m, err == nil, err
}

// ListFilter narrows a list.
type ListFilter int

// The list filters.
const (
	FilterAll ListFilter = iota
	FilterUnread
	FilterFlagged
	FilterAttachments
)

// ListQuery is a list of mail: a folder's, or (Folder 0) every account's Inbox; Class, when set,
// only Focused or Other.
type ListQuery struct {
	Folder model.FolderID
	Class  model.InboxClass
	Filter ListFilter
	// Threads, when given, keeps only these threads' rows (a list fetching again the rows a
	// change named).
	Threads []ThreadRef
}

// ThreadRef is one thread of an account.
type ThreadRef struct {
	Account model.AccountID
	Thread  model.ThreadID
}

// maxListThreads is the most threads one list is narrowed to.
const maxListThreads = 500

// Cursor is where a page of a list starts: the rows older than this date and id. The zero
// cursor starts at the newest.
type Cursor struct {
	Date time.Time
	ID   model.MessageID
}

// listToday is a page of a list read from the messages themselves, newest first, each thread
// collapsed to its newest message with ThreadCount the messages it has in the list's folder or
// folders: the list of a folder whose conversations are not filled yet (List).
func (s *Store) listToday(ctx context.Context, q ListQuery, before Cursor, limit int) ([]model.MessageRow, error) {
	scope, args := `m.folder IN (SELECT id FROM folder WHERE kind = 'inbox' AND account NOT IN `+hiddenAccounts+`)`, []any{}
	if q.Folder != 0 {
		scope, args = `m.folder = ?`, append(args, int64(q.Folder))
	}
	if len(q.Threads) > 0 {
		refs := q.Threads[:min(len(q.Threads), maxListThreads)]
		pairs := make([]string, 0, len(refs))
		for _, r := range refs {
			pairs, args = append(pairs, `(m.account = ? AND m.thread = ?)`), append(args, string(r.Account), string(r.Thread))
		}
		scope += ` AND (` + strings.Join(pairs, " OR ") + `)`
	}
	var conditions []string
	switch q.Filter {
	case FilterUnread:
		conditions = append(conditions, "is_read = 0")
	case FilterFlagged:
		conditions = append(conditions, "is_flagged = 1")
	case FilterAttachments:
		conditions = append(conditions, "has_attachment = 1")
	}
	if q.Class != "" {
		conditions, args = append(conditions, "inbox_class = ?"), append(args, string(q.Class))
	}
	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}
	page := ""
	if !before.Date.IsZero() || before.ID != 0 {
		at := before.Date.UnixNano()
		page, args = `AND (date < ? OR (date = ? AND id < ?))`, append(args, at, at, int64(before.ID))
	}
	args = append(args, clampLimit(limit, maxRows))
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, account, folder, uid, thread, from_name, from_email, to_json, cc_json,
			subject, preview, date, is_read, is_flagged, has_attachment, is_invitation, inbox_class,
			message_id_header, not_sent, is_protected, is_decrypted, sealed_subject, sealed_preview, is_phishing, size, keywords, has_body, cnt FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY account, thread ORDER BY date DESC, id DESC) AS rn FROM (
				SELECT `+messageColumns+` AS has_body, COUNT(*) OVER (PARTITION BY m.account, m.thread) AS cnt
				FROM message m WHERE `+scope+`)
			`+where+`)
		WHERE rn = 1 `+page+` ORDER BY date DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, wrap("messages", err)
	}
	out, err := scanMessages(rows, s.seal)
	return out, wrap("messages", err)
}

// removeByUIDs deletes the folder's (?1) messages with the uids of the JSON array ?2. Its uid > 0
// lets SQLite search the folder's uid index (message_folder_uid, partial on it) rather than read
// every message of the folder.
const removeByUIDs = `DELETE FROM message WHERE folder = ?1 AND uid > 0 AND uid IN (SELECT value FROM json_each(?2))`

// RemoveMessages removes the folder's messages with these uids, which the server no longer has.
func (s *Store) RemoveMessages(ctx context.Context, folder model.FolderID, uids []uint32) error {
	return s.inGroups(ctx, "remove messages", len(uids), func(tx execer, from, to int) error {
		_, err := tx.ExecContext(ctx, removeByUIDs, int64(folder), jsonOf(uids[from:to]))
		return err
	})
}

// RemoveMessage removes one message, numbered or not (a sent draft).
func (s *Store) RemoveMessage(ctx context.Context, id model.MessageID) error {
	_, err := s.exec(ctx, `DELETE FROM message WHERE id = ?`, int64(id))
	return wrap("remove message", err)
}

// RemoveGroups removes the messages of every group in one transaction, all or none, and answers
// each group's ThreadsLeaving, read before its own removal.
func (s *Store) RemoveGroups(ctx context.Context, groups [][]model.MessageID) ([][]model.MessageID, error) {
	var threads [][]model.MessageID
	err := s.write(ctx, "remove groups", func(tx execer) error {
		threads = make([][]model.MessageID, 0, len(groups))
		for _, ids := range groups {
			leaving, err := threadsLeaving(ctx, tx, ids)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := tx.ExecContext(ctx, `DELETE FROM message WHERE id = ?`, int64(id)); err != nil {
					return err
				}
			}
			threads = append(threads, leaving)
		}
		return nil
	})
	if err != nil {
		return nil, wrap("remove groups", err)
	}
	return threads, nil
}

// SetUID records the uid the server gave the message (a draft saved again).
func (s *Store) SetUID(ctx context.Context, message model.MessageID, uid uint32) error {
	return s.write(ctx, "set uid", func(tx execer) error { return number(ctx, tx, int64(message), int64(uid)) })
}

// HeldIn is how many messages are held here in the folders.
func (s *Store) HeldIn(ctx context.Context, folders []model.FolderID) (int, error) {
	if len(folders) == 0 {
		return 0, nil
	}
	args := make([]any, len(folders))
	for i, f := range folders {
		args[i] = int64(f)
	}
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM message WHERE folder IN (`+placeholders(len(folders))+`)`, args...).Scan(&n)
	return n, wrap("held in", err)
}

// FolderSpan is the lowest and the highest uid of the folder's messages the server has numbered;
// 0, 0 when it holds none.
func (s *Store) FolderSpan(ctx context.Context, folder model.FolderID) (lo, hi uint32, err error) {
	var low, high sql.NullInt64
	err = s.readDB(ctx).QueryRowContext(ctx, `SELECT MIN(uid), MAX(uid) FROM message WHERE folder = ? AND uid > 0`,
		int64(folder)).Scan(&low, &high)
	if err != nil || !low.Valid || !high.Valid {
		return 0, 0, wrap("folder span", err)
	}
	return uint32Of(low.Int64), uint32Of(high.Int64), nil
}

// FolderNumbered is how many of the folder's messages the server has numbered.
func (s *Store) FolderNumbered(ctx context.Context, folder model.FolderID) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, int64(folder)).Scan(&n)
	return n, wrap("folder numbered", err)
}

// FolderIndexRange is the folder's messages the server has numbered with uids lo to hi, by uid: the
// limit lowest of them.
func (s *Store) FolderIndexRange(ctx context.Context, folder model.FolderID, lo, hi uint32, limit int) (map[uint32]model.MessageID, error) {
	out := map[uint32]model.MessageID{}
	if limit <= 0 || hi < lo {
		return out, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT uid, id FROM message WHERE folder = ? AND uid > 0 AND uid BETWEEN ? AND ?
		ORDER BY uid LIMIT ?`, int64(folder), int64(lo), int64(hi), limit)
	if err != nil {
		return nil, wrap("folder index", err)
	}
	defer rows.Close()
	return scanIndex(rows, out)
}

// HeldFlags is what a message holds of its server's flags: read, flagged, the phishing mark and
// its keywords, beside its uid (as FlagsOf reads it; SetHeldFlags writes only the marks, FlagWrite).
type HeldFlags struct {
	Read, Flagged, Phishing bool
	Keywords                []string
	UID                     uint32
}

// FlagsOf is the flags each of ids holds, in one read; an id not held is left out.
func (s *Store) FlagsOf(ctx context.Context, ids []model.MessageID) (map[model.MessageID]HeldFlags, error) {
	out := make(map[model.MessageID]HeldFlags, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, is_read, is_flagged, is_phishing, keywords, uid FROM message
		WHERE id IN (SELECT value FROM json_each(?))`, jsonOf(ids))
	if err != nil {
		return nil, wrap("flags of", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var f HeldFlags
		var keywords string
		var uid int64
		if err := rows.Scan(&id, &f.Read, &f.Flagged, &f.Phishing, &keywords, &uid); err != nil {
			return nil, wrap("flags of", err)
		}
		f.Keywords, f.UID = decodeKeywords(keywords), uint32Of(uid)
		out[model.MessageID(id)] = f
	}
	return out, wrap("flags of", rows.Err())
}

// FlagWrite is one message's marks as the server has them (To) beside what was read of them
// before (Was, as FlagsOf read it).
type FlagWrite struct {
	Was, To HeldFlags
}

// SetHeldFlags records the read, flagged and phishing marks the server says each message has, all
// in one statement; keywords are left as they are and nothing is queued. Each mark is written only
// where the server's differs from what was read, and only while the message still holds what was
// read (compare-and-set in the statement): a mark the owner changed in between stays.
func (s *Store) SetHeldFlags(ctx context.Context, writes map[model.MessageID]FlagWrite) error {
	if len(writes) == 0 {
		return nil
	}
	rows := make([][7]int64, 0, len(writes))
	for _, id := range slices.Sorted(maps.Keys(writes)) {
		w := writes[id]
		rows = append(rows, [7]int64{int64(id), boolInt(w.Was.Read), boolInt(w.To.Read), boolInt(w.Was.Flagged),
			boolInt(w.To.Flagged), boolInt(w.Was.Phishing), boolInt(w.To.Phishing)})
	}
	_, err := s.exec(ctx, `UPDATE message SET
		is_read = CASE WHEN j.wr <> j.r AND message.is_read = j.wr THEN j.r ELSE message.is_read END,
		is_flagged = CASE WHEN j.wf <> j.f AND message.is_flagged = j.wf THEN j.f ELSE message.is_flagged END,
		is_phishing = CASE WHEN j.wp <> j.p AND message.is_phishing = j.wp THEN j.p ELSE message.is_phishing END
		FROM (SELECT value ->> 0 AS id, value ->> 1 AS wr, value ->> 2 AS r, value ->> 3 AS wf, value ->> 4 AS f,
			value ->> 5 AS wp, value ->> 6 AS p FROM json_each(?)) AS j
		WHERE message.id = j.id AND (
			(j.wr <> j.r AND message.is_read = j.wr) OR (j.wf <> j.f AND message.is_flagged = j.wf)
			OR (j.wp <> j.p AND message.is_phishing = j.wp))`, jsonOf(rows))
	return wrap("set held flags", err)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// heldGroup is how many uids HeldUIDs looks up in one query.
const heldGroup = 5_000

// HeldUIDs is those of uids the folder holds, numbered by the server, by uid.
func (s *Store) HeldUIDs(ctx context.Context, folder model.FolderID, uids []uint32) (map[uint32]model.MessageID, error) {
	out := map[uint32]model.MessageID{}
	for group := range slices.Chunk(uids, heldGroup) {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT uid, id FROM message WHERE folder = ? AND uid > 0
			AND uid IN (SELECT value FROM json_each(?))`, int64(folder), jsonOf(group))
		if err != nil {
			return nil, wrap("held uids", err)
		}
		_, err = scanIndex(rows, out)
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// scanIndex adds rows of (uid, id) to out.
func scanIndex(rows *sql.Rows, out map[uint32]model.MessageID) (map[uint32]model.MessageID, error) {
	for rows.Next() {
		var uid, id int64
		if err := rows.Scan(&uid, &id); err != nil {
			return nil, wrap("folder index", err)
		}
		if u := uint32Of(uid); u > 0 {
			out[u] = model.MessageID(id)
		}
	}
	return out, wrap("folder index", rows.Err())
}

// movedAway is the source uids of the folder's (?1) pending changes no message there holds, looked
// up through the folder's uid index (uid > 0, as removeByUIDs).
const movedAway = `SELECT p.source_uid FROM pending_action p
	WHERE p.source_folder = ?1 AND p.source_uid > 0
	AND NOT EXISTS (SELECT 1 FROM message m WHERE m.folder = ?1 AND m.uid > 0 AND m.uid = p.source_uid)`

// MovedAwayUIDs are the uids of the folder the owner moved or deleted here while the server has
// still to hear of it: the server still lists them there, but they are not new mail.
func (s *Store) MovedAwayUIDs(ctx context.Context, folder model.FolderID) (map[uint32]bool, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, movedAway, int64(folder))
	if err != nil {
		return nil, wrap("moved away", err)
	}
	defer rows.Close()
	out := map[uint32]bool{}
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, wrap("moved away", err)
		}
		if u := uint32Of(uid); u > 0 {
			out[u] = true
		}
	}
	return out, wrap("moved away", rows.Err())
}

// Correspondents are the lowercase addresses the account's owner has written to (the recipients
// of its Sent mail).
func (s *Store) Correspondents(ctx context.Context, account model.AccountID) (map[string]bool, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.to_json, m.cc_json FROM message m JOIN folder f ON f.id = m.folder
		WHERE m.account = ? AND f.kind = 'sent' ORDER BY m.date DESC LIMIT 20000`, string(account))
	if err != nil {
		return nil, wrap("correspondents", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var to, cc string
		if err := rows.Scan(&to, &cc); err != nil {
			return nil, wrap("correspondents", err)
		}
		for _, a := range append(decodeAddresses(to), decodeAddresses(cc)...) {
			out[strings.ToLower(a.Email)] = true
		}
	}
	return out, wrap("correspondents", rows.Err())
}

// SetOverride sets how a sender's mail is sorted, and re-sorts the mail already held from them
// (SortSender, then SortRest), all before it returns.
func (s *Store) SetOverride(ctx context.Context, sender string, class model.InboxClass) error {
	if _, _, err := s.SortSender(ctx, sender, class); err != nil {
		return err
	}
	return s.SortRest(ctx, sender, class, nil)
}

// FirstPage is how many rows of a list the owner sees first: a change to many messages makes
// those in the transaction that answers them, the rest after in groups.
const FirstPage = 100

// FirstPageRows is how many rows of a list the owner sees first in this store.
func (s *Store) FirstPageRows() int {
	if s.pool.FirstPage > 0 {
		return s.pool.FirstPage
	}
	return FirstPage
}

// SortSender sets how a sender's mail is sorted, and re-sorts their mail in the page of each Inbox
// the owner sees (as new as the first FirstPage rows of the list the mail leaves), in one
// transaction.
// It answers the messages it sorted, and how many messages are held from the sender, every one of
// them sorted there once SortRest has sorted the rest: a count of the sender's index alone, so it
// reads no message.
func (s *Store) SortSender(ctx context.Context, sender string, class model.InboxClass) ([]Placed, int, error) {
	if class != model.InboxFocused && class != model.InboxOther {
		return nil, 0, &storeError{op: "set override", err: errors.New("not an inbox class")}
	}
	key := strings.ToLower(sender)
	first, err := s.senderOnFirstPage(ctx, sender, class)
	if err != nil {
		return nil, 0, wrap("set override", err)
	}
	var held int
	if err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE from_key = ?`, key).Scan(&held); err != nil {
		return nil, 0, wrap("set override", err)
	}
	err = s.writeRows(ctx, "set override", len(first), func(tx execer) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sender_override (email, class) VALUES (?, ?)
			ON CONFLICT (email) DO UPDATE SET class = excluded.class`, key, string(class)); err != nil {
			return err
		}
		return resort(ctx, tx, key, class, first)
	})
	if err != nil {
		return nil, 0, err
	}
	return first, held, nil
}

// senderOnFirstPage is the sender's mail not in class in the page of each Inbox the owner sees:
// as new as the oldest row of the first page of the list the mail leaves (Focused's when it goes
// to Other), at most FirstPage messages of the newest, found
// through the sender's own index of their mail (person_message) once the people are filled; an
// Inbox whose conversations are not filled yet, or every Inbox while the people are not, gives the
// sender's newest page there instead, as before.
func (s *Store) senderOnFirstPage(ctx context.Context, sender string, class model.InboxClass) ([]Placed, error) {
	key := strings.ToLower(sender)
	inboxes, err := s.listedFolders(ctx, 0)
	if err != nil {
		return nil, err
	}
	people, err := fillDone(ctx, s.readDB(ctx), fillPeople)
	if err != nil {
		return nil, err
	}
	leaving := model.InboxFocused
	if class == model.InboxFocused {
		leaving = model.InboxOther
	}
	var out []Placed
	since, kept := int64(math.MaxInt64), []int64(nil)
	for _, f := range inboxes {
		if !f.filled || !people {
			page, err := placedWhere(ctx, s.readDB(ctx), `SELECT id, account, folder FROM message WHERE folder = ? AND from_key = ?
				AND inbox_class != ? ORDER BY date DESC, id DESC LIMIT ?`, int64(f.id), key, string(class), s.FirstPageRows())
			if err != nil {
				return nil, err
			}
			out = append(out, page...)
			continue
		}
		// The date of the oldest row of the list's first page; a list shorter than a page shows all.
		var oldest int64
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT newest_date FROM conversation WHERE folder = ? AND view = ?
			ORDER BY newest_date DESC, newest DESC LIMIT 1 OFFSET ?`, int64(f.id), string(leaving), s.FirstPageRows()-1).Scan(&oldest)
		if errors.Is(err, sql.ErrNoRows) {
			oldest = math.MinInt64
		} else if err != nil {
			return nil, err
		}
		since = min(since, oldest)
		kept = append(kept, int64(f.id))
	}
	if len(kept) == 0 {
		return out, nil
	}
	page, err := placedWhere(ctx, s.readDB(ctx), `SELECT m.id, m.account, m.folder FROM (SELECT message FROM person_message
			WHERE address IN (?, lower(trim(?))) AND date >= ? AND role & 1 = 1 ORDER BY date DESC LIMIT ?) p
		JOIN message m ON m.id = p.message
		WHERE m.from_key = ? AND m.inbox_class != ? AND m.folder IN (SELECT value FROM json_each(?))`,
		key, sender, since, s.FirstPageRows(), key, string(class), jsonOf(kept))
	if err != nil {
		return nil, err
	}
	return append(out, page...), nil
}

// SortRest re-sorts the sender's held mail SortSender left, in groups, page after page (bulkPage
// rows, the newest first) until none is left, while the sender's override still sorts it there (a
// later change of it re-sorts their mail itself); landed, when not nil, is told of each group once
// it is written. A ctx that ends stops it between groups.
func (s *Store) SortRest(ctx context.Context, sender string, class model.InboxClass, landed func([]Placed)) error {
	key := strings.ToLower(sender)
	below := int64(math.MaxInt64)
	for {
		rest, err := placedWhere(ctx, s.readDB(ctx), `SELECT id, account, folder FROM message WHERE from_key = ? AND inbox_class != ?
			AND id < ? ORDER BY id DESC LIMIT ?`, key, string(class), below, s.BulkPageRows())
		if err != nil {
			return wrap("set override", err)
		}
		if len(rest) == 0 {
			return nil
		}
		err = s.inGroupsThen(ctx, "set override", len(rest), func(tx execer, from, to int) error {
			return resort(ctx, tx, key, class, rest[from:to])
		}, func(from, to int) {
			if landed != nil {
				landed(rest[from:to])
			}
		})
		if err != nil {
			return err
		}
		if len(rest) < s.BulkPageRows() {
			return nil
		}
		below = int64(rest[len(rest)-1].ID)
	}
}

// resort sorts the messages from the sender key into class, while the sender's override says so.
func resort(ctx context.Context, tx execer, key string, class model.InboxClass, part []Placed) error {
	ids := make([]model.MessageID, len(part))
	for i, p := range part {
		ids[i] = p.ID
	}
	_, err := tx.ExecContext(ctx, `UPDATE message SET inbox_class = ? WHERE id IN (SELECT value FROM json_each(?)) AND from_key = ?
		AND EXISTS (SELECT 1 FROM sender_override WHERE email = ? AND class = ?)`,
		string(class), jsonOf(ids), key, key, string(class))
	return err
}

// Placed is a message and where it is.
type Placed struct {
	ID      model.MessageID
	Account model.AccountID
	Folder  model.FolderID
}

// placedWhere is the messages a query of id, account and folder answers.
func placedWhere(ctx context.Context, q execer, query string, args ...any) ([]Placed, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Placed
	for rows.Next() {
		var p Placed
		var id, folder int64
		var account string
		if err := rows.Scan(&id, &account, &folder); err != nil {
			return nil, err
		}
		p.ID, p.Account, p.Folder = model.MessageID(id), model.AccountID(account), model.FolderID(folder)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Overrides is every sender override, by lowercase address.
func (s *Store) Overrides(ctx context.Context) (map[string]model.InboxClass, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT email, class FROM sender_override LIMIT ?`, maxRows*10)
	if err != nil {
		return nil, wrap("overrides", err)
	}
	defer rows.Close()
	out := map[string]model.InboxClass{}
	for rows.Next() {
		var email, class string
		if err := rows.Scan(&email, &class); err != nil {
			return nil, wrap("overrides", err)
		}
		if c := model.InboxClass(class); c == model.InboxFocused || c == model.InboxOther {
			out[email] = c
		}
	}
	return out, wrap("overrides", rows.Err())
}

// byFolderUID finds a folder's message by its uid (folder, then uid), through the folder's uid
// index: that index holds only numbered rows, so the condition says the uid is one.
const byFolderUID = `folder = ? AND uid = ? AND uid > 0`
