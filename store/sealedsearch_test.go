// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// sealedSearchStore is searchStore with a sealer that makes fingerprints, and a few messages kept
// encrypted, from bo@example.org, whose protected words ("zebrafinch", "budget", "spring") only
// their fingerprints hold.
func sealedSearchStore(t *testing.T, n int) *fixture {
	t.Helper()
	f := searchStore(t, n)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	for i := range 5 {
		f.openedMessage(uint32(90_000+i), "bo@example.org")
	}
	return f
}

// foundSealedToday is what matching every message against the search's words found before a
// search with a sealer was a page: each word's matches in the index joined to the messages whose
// fingerprints hold it, all words' intersected, the filters applied, newest first.
func foundSealedToday(t *testing.T, s *Store, q MailSearch) []model.MessageID {
	t.Helper()
	var sets []string
	var args []any
	for _, p := range searchParts(q) {
		columns := ""
		if p.columns != "" {
			columns = p.columns + " : "
		}
		words := queryWords(p.text)
		for i, w := range words {
			fts := `"` + w + `"`
			if i == len(words)-1 {
				fts += "*"
			}
			set := "SELECT rowid AS id FROM message_fts WHERE message_fts MATCH ?"
			args = append(args, columns+"("+fts+")")
			var sealed []string
			for _, part := range SearchWords(w) {
				var hashes []any
				for _, field := range p.fields {
					for _, h := range s.seal.Words(field, part) {
						hashes = append(hashes, h)
					}
				}
				if len(hashes) > 0 {
					sealed = append(sealed, "SELECT message AS id FROM sealed_word WHERE word IN ("+placeholders(len(hashes))+")")
					args = append(args, hashes...)
				}
			}
			if len(sealed) > 0 {
				set += " UNION SELECT id FROM (" + strings.Join(sealed, " INTERSECT ") + ")"
			}
			sets = append(sets, "SELECT id FROM ("+set+")")
		}
	}
	query := `SELECT m.id FROM message m WHERE m.id IN (` + strings.Join(sets, " INTERSECT ") + `)`
	for _, a := range q.Accounts {
		query, args = query+" AND m.account = ?", append(args, string(a))
	}
	for _, f := range q.Folders {
		query, args = query+" AND m.folder = ?", append(args, int64(f))
	}
	if q.Unread != nil {
		query, args = query+" AND m.is_read = ?", append(args, !*q.Unread)
	}
	if len(q.Folders) == 0 {
		query += " AND " + oneCopyCondition
	}
	rows, err := s.db.Query(query+" ORDER BY m.date DESC, m.id DESC", args...)
	mustOK(t, err)
	defer rows.Close()
	var out []model.MessageID
	for rows.Next() {
		var id int64
		mustOK(t, rows.Scan(&id))
		out = append(out, model.MessageID(id))
	}
	mustOK(t, rows.Err())
	return out
}

// With a sealer (the full build always has one) a search costs a page as without one: the plain
// words are counted by the vocabulary and take the same paths, a short last word is checked by the
// mail's own words first, and the mail kept encrypted is found by its fingerprints beside them,
// with what matching every message found.
func TestSearchWithASealerIsAPage(t *testing.T) {
	f := sealedSearchStore(t, 400)
	f.s.searchRare = 20
	for _, c := range []struct {
		text   string
		paths  []string
		most   int
		sealed bool
	}{
		{"meeting", []string{pathCheck}, 40, false},
		{"m", []string{pathOwn}, 60, false},
		{"me", []string{pathOwn}, 60, false},
		{"zebrafinch", []string{pathRare}, 10, true},
		{"bo zebrafinch", []string{pathRare}, 10, true},
		{"budget spring", []string{pathRare}, 10, true},
		{"spring meeting", []string{pathRare}, 10, false},
		{"zeta", []string{pathRare}, 20, false},
	} {
		for _, q := range searchCases(f, c.text) {
			r := &searchPaths{}
			f.s.searched = r.note
			got, want := foundInPages(t, f.s, q, 10), foundSealedToday(t, f.s, q)
			if !slices.Equal(got, want) {
				t.Fatalf("%+v found %v, want %v", q, got, want)
			}
			if c.sealed && q.Unread == nil && len(q.Folders) == 0 && len(want) == 0 {
				t.Fatalf("%+v found no mail kept encrypted", q)
			}
			if len(r.paths) == 0 || !slices.Contains(c.paths, r.paths[0]) {
				t.Fatalf("%+v took the paths %v, want %v first", q, r.paths, c.paths)
			}
			if slices.Max(r.candidates) > c.most {
				t.Fatalf("%+v read %v candidates per page", q, r.candidates)
			}
		}
	}
}
