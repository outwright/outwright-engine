// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"
)

// Two common words that rarely meet ("invoice january": each in many messages, both in three) read
// their few matches and answer from them: the page costs the matches, never a walk of the scope.
func TestCommonWordsRarelyTogetherAnswerFromTheirMatches(t *testing.T) {
	f := newFixture(t)
	f.s.searchRare = 20
	for i := range 400 {
		subject := "note"
		switch {
		case i%100 == 7:
			subject = "invoice january"
		case i%2 == 0:
			subject = "invoice"
		default:
			subject = "january"
		}
		f.upsert(f.inbox.ID, msg{uid: uint32(i + 1), subject: subject, minutes: float64(i)})
	}
	for _, q := range searchCases(f, "invoice january") {
		r := &searchPaths{}
		f.s.searched = r.note
		got, want := foundInPages(t, f.s, q, 10), foundToday(t, f.s, q)
		if !slices.Equal(got, want) {
			t.Fatalf("%+v found %v, want %v", q, got, want)
		}
		for i, p := range r.paths {
			if p != pathRare || r.candidates[i] > 4 {
				t.Fatalf("%+v page %d took the %s path reading %d candidates, want its few matches", q, i, p, r.candidates[i])
			}
		}
	}
}

// The scratch index a short word's search checks the mail's own words in lives in memory, in a
// database of the connection's own with no file: the words it holds never reach a temporary file.
func TestTheScratchIndexHasNoFile(t *testing.T) {
	f := newFixture(t)
	conn, err := f.s.db.Conn(ctx)
	mustOK(t, err)
	defer conn.Close()
	for range 2 {
		mustOK(t, scratchSearch(ctx, conn))
	}
	var file string
	var tables int
	mustOK(t, conn.QueryRowContext(ctx, `SELECT d.file, (SELECT COUNT(*) FROM `+scratchSchema+`.sqlite_schema WHERE name = 'search_check')
		FROM pragma_database_list d WHERE d.name = ?`, scratchSchema).Scan(&file, &tables))
	if file != "" || tables != 1 {
		t.Fatalf("the scratch index is in %q (%d tables)", file, tables)
	}
	var temp int
	mustOK(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM temp.sqlite_schema WHERE name LIKE 'search_check%'`).Scan(&temp))
	if temp != 0 {
		t.Fatalf("the temporary schema holds %d of its tables", temp)
	}
}
