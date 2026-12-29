// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on a search.
const (
	// maxQueryWords is the most words of a query.
	maxQueryWords = 16
	// maxQueryText is the most bytes of a query read.
	maxQueryText = 1_000
	// maxSuggestions is the most words suggested.
	maxSuggestions = 20
)

// SearchFilter narrows a search: any of them on at once.
type SearchFilter struct {
	Unread, Flagged, Attachments bool
	// OlderThan, when set, keeps only mail from before it.
	OlderThan time.Time
}

// Count is how many of unread, flagged and attachments are on.
func (f SearchFilter) Count() int {
	n := 0
	for _, on := range []bool{f.Unread, f.Flagged, f.Attachments} {
		if on {
			n++
		}
	}
	return n
}

// Search is the mail of an account, or ("") of every account, whose subject, sender, preview or
// held body has words starting with each word of text, narrowed by filter; newest first. It is
// FindMail's search of words (find.go).
func (s *Store) Search(ctx context.Context, account model.AccountID, text string, filter SearchFilter, limit int) ([]model.MessageRow, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	q := MailSearch{Text: text, Before: filter.OlderThan}
	if account != "" {
		q.Accounts = []model.AccountID{account}
	}
	on := true
	if filter.Unread {
		q.Unread = &on
	}
	if filter.Flagged {
		q.Flagged = &on
	}
	if filter.Attachments {
		q.Attachments = &on
	}
	rows, err := s.findMail(ctx, q, Cursor{}, limit)
	return rows, wrap("search", err)
}

// folded is text as search compares it: lowercase, without accents.
func folded(text string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(text) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// SuggestedWords are words of the mail held that start with the last word of prefix (at least
// two letters), longer than it, the ones in most messages first: chosen among the first
// maxSuggestTerms terms of the vocabulary that start with it, so a short prefix reads a page.
func (s *Store) SuggestedWords(ctx context.Context, prefix string, limit int) ([]string, error) {
	words := strings.FieldsFunc(folded(truncate(prefix, maxQueryText)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	if len(words) == 0 {
		return nil, nil
	}
	last := words[len(words)-1]
	if n := len([]rune(last)); n < 2 || n > 64 {
		return nil, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT term FROM (SELECT term, doc FROM message_vocab WHERE term >= ?1 AND term < ?2 LIMIT ?3)
		WHERE term != ?1 ORDER BY doc DESC, term LIMIT ?4`, last, last+"\U0010FFFF", maxSuggestTerms+1, clampLimit(limit, maxSuggestions))
	if err != nil {
		return nil, wrap("suggested words", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, wrap("suggested words", err)
		}
		out = append(out, term)
	}
	return out, wrap("suggested words", rows.Err())
}

// likeEscaped is text with LIKE's wildcards and its escape character escaped by a backslash.
func likeEscaped(text string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
}

// Bounds on a search of events and contacts.
const (
	// maxEventResults is the most events a search gives.
	maxEventResults = 100
	// maxEventMatches is the most matching occurrences an event search reads.
	maxEventMatches = 1_000
)

// prefixQuery is text as an FTS5 query of its words (runs of letters and numbers, folded), each a
// word's start; false when it has none.
func prefixQuery(text string) (string, bool) {
	words := strings.FieldsFunc(folded(truncate(text, maxQueryText)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	words = words[:min(len(words), maxQueryWords)]
	if len(words) == 0 {
		return "", false
	}
	for i, w := range words {
		words[i] = `"` + w + `"*`
	}
	return strings.Join(words, " "), true
}

// SearchEvents is the events whose title, place, notes or people have words starting with each
// word of text (case and accents ignored). One per event: its first occurrence ending after now,
// else its last; the upcoming nearest first, then the past most recent first. As the calendar shows
// them: no hidden event, no occurrence the owner declined by itself. Only the calendars given when
// there are some.
func (s *Store) SearchEvents(ctx context.Context, text string, now time.Time, limit int, calendars ...model.CalendarID) ([]model.CalendarEvent, error) {
	match, ok := prefixQuery(text)
	wanted := clampLimit(limit, maxEventResults)
	if !ok || wanted == 0 {
		return nil, nil
	}
	filter, extra := "", []any{}
	if len(calendars) > 0 {
		calendars = calendars[:min(len(calendars), maxRows)]
		filter = " AND +e.calendar IN (" + placeholders(len(calendars)) + ")"
		for _, c := range calendars {
			extra = append(extra, int64(c))
		}
	}
	var found []model.CalendarEvent
	err := s.read(ctx, "search events", func(tx execer) error {
		timed, allDay, err := longest(ctx, tx)
		if err != nil {
			return err
		}
		// One occurrence per event, so a long past never crowds out what is next: the occurrences
		// ending after now walked by start from as far back as the longest one laid out, each
		// event's first its own; then those ended before, walked back from now, each event not
		// found yet by its last. Each event found is left out of the next reads, so a repeating
		// one fills no page.
		ahead := now.Add(-max(timed, allDay+allDaySlack))
		walks := []struct {
			where, order string
			args         []any
		}{
			{`o.start_utc >= ? AND o.end_utc > ?`, `o.start_utc, o.end_utc, o.event`, []any{unixFloor(ahead), now.Unix()}},
			{`o.start_utc <= ? AND o.end_utc <= ?`, `o.start_utc DESC, o.end_utc DESC, o.event DESC`, []any{now.Unix(), now.Unix()}},
		}
		seen := map[model.EventID]bool{}
		read := 0
		for _, walk := range walks {
			for read < maxEventMatches && len(found) < wanted {
				ids := make([]any, 0, len(seen))
				for id := range seen {
					ids = append(ids, int64(id))
				}
				page := min(2*(wanted-len(found))+8, maxEventMatches-read)
				rows, err := tx.QueryContext(ctx, occurrenceSelect+` WHERE `+walk.where+` AND e.hidden = 0 AND `+listedEvent+filter+`
					AND +o.id IN (SELECT rowid FROM occurrence_fts WHERE occurrence_fts MATCH ?)
					AND +o.event NOT IN (SELECT value FROM json_each(?))
					ORDER BY `+walk.order+` LIMIT ?`,
					append(append(slices.Clone(walk.args), extra...), match, jsonOf(ids), page)...)
				if err != nil {
					return err
				}
				got, err := scanEvents(rows, true)
				if err != nil {
					return err
				}
				read += len(got)
				for _, e := range got {
					if !seen[e.ID] && len(found) < wanted {
						seen[e.ID] = true
						found = append(found, e)
					}
				}
				if len(got) < page {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, wrap("search events", err)
	}
	return found, nil
}

// SearchContacts is the contacts of the books given (nil for every book) with a word of their name,
// organisation or addresses starting with each word of text (case and accents ignored), or a phone
// number holding text's digits (leading zeros aside): any of them when text is a number alone, at
// least three in other text. Text with nothing in it is every contact. In the order of the names
// shown, from the offset'th on; a queued delete is left out.
func (s *Store) SearchContacts(ctx context.Context, text string, books []model.AddressBookID, offset, limit int) ([]model.Contact, error) {
	text = strings.TrimSpace(truncate(text, maxQueryText))
	wanted := clampLimit(limit, maxContactResults)
	if wanted == 0 || (books != nil && len(books) == 0) {
		return nil, nil
	}
	conditions, args, ok := contactMatch(text)
	if !ok {
		return nil, nil
	}
	// Walked in the order of the names shown (contact_name) until the page is full: a page of a
	// common word reads about a page, and a rare one at most the contacts held.
	query := `SELECT ` + contactColumns + ` FROM contact INDEXED BY contact_name WHERE ` + listedContact
	if len(conditions) > 0 {
		query += ` AND (` + strings.Join(conditions, " OR ") + `)`
	}
	if books != nil {
		query += ` AND address_book IN (?` + strings.Repeat(`, ?`, len(books)-1) + `)`
		for _, b := range books {
			args = append(args, int64(b))
		}
	}
	// In the order of the names shown, kept in name_key, so a page is read alone.
	return s.contactsWhere(ctx, "search contacts", query+` ORDER BY name_key, id LIMIT ? OFFSET ?`,
		append(args, wanted, min(max(offset, 0), maxRows))...)
}

// fillNameKeys gives the contacts held from before the name key theirs, a batch at a time.
func (s *Store) fillNameKeys(ctx context.Context) error {
	// A store at a schema before the key (a test of an old migration) has nothing to fill.
	var has int
	if err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('contact') WHERE name = 'name_key'`).Scan(&has); err != nil {
		return wrap("fill name keys", err)
	}
	if has == 0 {
		return nil
	}
	for range maxRows {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, details_json FROM contact WHERE name_key IS NULL LIMIT 500`)
		if err != nil {
			return wrap("fill name keys", err)
		}
		type keyed struct {
			id  int64
			key string
		}
		var batch []keyed
		for rows.Next() {
			var id int64
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				_ = rows.Close()
				return wrap("fill name keys", err)
			}
			var d model.ContactDetails
			_ = json.Unmarshal(raw, &d)
			batch = append(batch, keyed{id, d.NameKey()})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return wrap("fill name keys", err)
		}
		if len(batch) == 0 {
			return nil
		}
		err = s.write(ctx, "fill name keys", func(tx execer) error {
			for _, k := range batch {
				if _, err := tx.ExecContext(ctx, `UPDATE contact SET name_key = ? WHERE id = ?`, k.key, k.id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// contactMatch is what a contact matching text has, as SQL conditions any of which will do: none
// for empty text (every contact); false when text can match nothing.
func contactMatch(text string) ([]string, []any, bool) {
	if text == "" {
		return nil, nil, true
	}
	var digits strings.Builder
	number, anyDigit := true, false
	for _, r := range text {
		switch {
		case r >= '0' && r <= '9':
			anyDigit = true
			if digits.Len() > 0 || r != '0' {
				digits.WriteRune(r)
			}
		case !strings.ContainsRune(" +-()./", r):
			number = false
		}
	}
	if number = number && anyDigit; number && digits.Len() == 0 {
		// Zeros alone.
		digits.WriteByte('0')
	}
	match, byName := prefixQuery(text)
	byPhone := digits.Len() >= 3 || (number && digits.Len() > 0)
	var conditions []string
	var args []any
	if byName {
		conditions, args = append(conditions, `id IN (SELECT rowid FROM contact_fts WHERE contact_fts MATCH ?)`), append(args, match)
	}
	if byPhone {
		conditions, args = append(conditions, `phone_digits LIKE ? ESCAPE '\'`), append(args, "%"+digits.String()+"%")
	}
	return conditions, args, len(conditions) > 0
}
