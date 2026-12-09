// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/outwright/outwright-engine/model"
)

func TestSearchFindsBySubjectSenderAndPreview(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Work", "anna@work.example", 1)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Fakturan för oktober", from: "kassa@example.org"})
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, subject: "Faktura igen"})
	if got := subjects(f.search("faktur")); len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	mine, err := f.s.Search(ctx, f.account.ID, "faktur", SearchFilter{}, 10)
	f.must(err)
	if !slices.Equal(subjects(mine), []string{"Fakturan för oktober"}) {
		t.Fatalf("got %v", subjects(mine))
	}
	if len(f.search("kassa")) != 1 || len(f.search("FOR")) != 1 {
		t.Fatal("sender or accent-free search missed")
	}
}

func TestATextSearchTakesTheFilter(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "lunch", minutes: 1}, msg{uid: 2, subject: "lunch med bilaga", minutes: 2})[1]
	f.must(f.s.SetBody(ctx, id, []byte("x"), BodyFacts{Read: true, HasAttachment: true}))
	got, err := f.s.Search(ctx, "", "lunch", SearchFilter{Attachments: true}, 10)
	f.must(err)
	if !slices.Equal(subjects(got), []string{"lunch med bilaga"}) || len(f.search("lunch")) != 2 {
		t.Fatalf("got %v", subjects(got))
	}
}

// TestAQuoteBeforeACombiningMarkDoesNotBreakTheSearch: it is dropped from the FTS5 query.
func TestAQuoteBeforeACombiningMarkDoesNotBreakTheSearch(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "hej"})
	if len(f.search("a\"́b")) != 0 {
		t.Fatal("found")
	}
}

func TestSuggestionsCompleteTheWordMostMessagesFirst(t *testing.T) {
	f := newFixture(t)
	var ms []msg
	for i, s := range []string{"performance", "performance", "performance plan", "personal", "per", "per"} {
		ms = append(ms, msg{uid: uint32(i + 1), subject: s})
	}
	f.upsert(f.inbox.ID, ms...)
	suggest := func(prefix string, limit int) []string {
		got, err := f.s.SuggestedWords(ctx, prefix, limit)
		f.must(err)
		return got
	}
	if got := suggest("Per", 3); !slices.Equal(got, []string{"performance", "personal"}) {
		t.Fatalf("got %v", got)
	}
	if got := suggest("p", 3); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	if got := suggest("perf", 1); !slices.Equal(got, []string{"performance"}) {
		t.Fatalf("got %v", got)
	}
	if got := suggest("PÉR", 3); len(got) != 2 {
		t.Fatalf("an accented prefix: %v", got)
	}
}

// TestSearchToleratesAnyText: whatever is typed, a search answers within its limit.
func TestSearchToleratesAnyText(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "per cent"}, msg{uid: 2, subject: "hej", to: []string{"bo@example.org"}})
	const seed = 0x5EA2C4
	rng := rand.New(rand.NewPCG(seed, seed))
	specials := []rune{'%', '_', '\\', '"', '*', '\'', ' ', '-', '^', ':', '(', ')', '@', '1', '/'}
	for round := range 500 {
		var b strings.Builder
		for range rng.IntN(17) {
			if rng.IntN(2) == 0 {
				b.WriteRune(specials[rng.IntN(len(specials))])
			} else {
				b.WriteRune(rune(0x20 + rng.IntN(0x2FFF-0x20)))
			}
		}
		text := b.String()
		if got, err := f.s.Search(ctx, "", text, SearchFilter{Flagged: round%2 == 0}, 3); err != nil || len(got) > 3 {
			t.Fatalf("seed %x round %d %q: %d %v", seed, round, text, len(got), err)
		}
		if got, err := f.s.SuggestedWords(ctx, text, 3); err != nil || len(got) > 3 {
			t.Fatalf("seed %x round %d %q: %d %v", seed, round, text, len(got), err)
		}
	}
}

func TestTheSearchFilterCounts(t *testing.T) {
	if (SearchFilter{Unread: true, Flagged: true}).Count() != 2 || (SearchFilter{OlderThan: minutes(1)}).Count() != 0 {
		t.Fatal("wrong count")
	}
}

// searchStore is a store of two accounts holding n messages over their folders, some in two
// copies, whose subjects are drawn from words of every frequency: "meeting" in most, "metro" in
// some, "zeta" in a few, and one of 250 words starting "zz" in each.
func searchStore(t *testing.T, n int) *fixture {
	t.Helper()
	f := newFixture(t)
	work := f.addAccount("Work", "anna@work.example", 1)
	folders := append(f.folders(f.account.ID), f.folders(work.ID)...)
	rnd := rand.New(rand.NewPCG(31, 32))
	for i := range n {
		folder := folders[rnd.IntN(len(folders))]
		var words []string
		if rnd.IntN(10) != 0 {
			words = append(words, "meeting")
		}
		if rnd.IntN(3) == 0 {
			words = append(words, "metro")
		}
		if rnd.IntN(60) == 0 {
			words = append(words, "zeta")
		}
		words = append(words, fmt.Sprintf("zz%03d", rnd.IntN(250)))
		m := msg{uid: uint32(i + 1), subject: strings.Join(words, " "), minutes: float64(rnd.IntN(2000)), read: rnd.IntN(2) == 0}
		if rnd.IntN(8) == 0 {
			m.emailID = fmt.Sprintf("e%d", rnd.IntN(20))
		}
		f.upsert(folder.ID, m)
	}
	return f
}

// foundToday is every message a search of words finds as the store found it before it chose a
// path: every match, the copy oneCopy keeps unless in folders given, sorted by date.
func foundToday(t *testing.T, s *Store, q MailSearch) []model.MessageID {
	t.Helper()
	match, ok := ftsQuery(q.Text)
	if !ok {
		t.Fatal("no words")
	}
	query, args := `SELECT m.id FROM message m WHERE m.id IN (SELECT rowid FROM message_fts WHERE message_fts MATCH ?)`, []any{match}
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

// searchPaths is what a search's path tells: each page's path and the candidates it read.
type searchPaths struct {
	paths      []string
	candidates []int
}

func (r *searchPaths) note(path string, candidates int) {
	r.paths, r.candidates = append(r.paths, path), append(r.candidates, candidates)
}

// foundInPages is every message a search finds, a page of n at a time.
func foundInPages(t *testing.T, s *Store, q MailSearch, n int) []model.MessageID {
	t.Helper()
	var out []model.MessageID
	var at Cursor
	for range 10_000 {
		page, err := s.FindMail(ctx, q, at, n)
		mustOK(t, err)
		out = append(out, ids(page)...)
		if len(page) < n {
			return out
		}
		last := page[len(page)-1]
		at = Cursor{Date: last.Date, ID: last.ID}
	}
	t.Fatal("the search never ended")
	return nil
}

// searchCases are the searches of searchStore's words: alone, and narrowed by account, folder
// and unread.
func searchCases(f *fixture, text string) []MailSearch {
	unread := true
	return []MailSearch{{Text: text}, {Text: text, Accounts: []model.AccountID{f.account.ID}},
		{Text: text, Folders: []model.FolderID{f.inbox.ID}}, {Text: text, Unread: &unread}}
}

// A word in most mail walks the mail newest first and checks each message, so a page reads about
// a page of messages; a prefix of many words does too, by the words' set. Each finds what
// matching every message and sorting them all found.
func TestSearchFrequentWordIsAPage(t *testing.T) {
	f := searchStore(t, 400)
	f.s.searchRare = 20
	// The vocabulary's paths alone: no last word is short enough for the mail's own words.
	f.s.searchShort = 0
	for _, c := range []struct{ text, path string }{
		{"meeting", pathCheck}, {"m", pathCheck}, {"me", pathCheck}, {"metro meet", ""}, {"zz", pathSet},
	} {
		for _, q := range searchCases(f, c.text) {
			r := &searchPaths{}
			f.s.searched = r.note
			if got, want := foundInPages(t, f.s, q, 10), foundToday(t, f.s, q); !slices.Equal(got, want) {
				t.Fatalf("%+v found %v, want %v", q, got, want)
			}
			for i, p := range r.paths {
				if p != c.path && (c.path != "" || p != pathCheck && p != pathSet) {
					t.Fatalf("%+v page %d took the %s path, want %s", q, i, p, c.path)
				}
			}
			// "meeting" is in 9 of 10 messages and the unread half of them: a page of ten reads
			// a few dozen at most.
			if c.text == "meeting" && slices.Max(r.candidates) > 40 {
				t.Fatalf("%+v read %v candidates per page", q, r.candidates)
			}
		}
	}
}

// A short last word, which starts many words of the vocabulary, walks the mail newest first and
// checks each group of messages by their own words, never reading the vocabulary: a page reads
// about a page of messages. One in little of the mail is found all the same, through the
// vocabulary once the walk has read a few pages without filling one.
func TestSearchShortPrefixChecksTheMailsOwnWords(t *testing.T) {
	f := searchStore(t, 400)
	f.s.searchRare = 20
	for _, c := range []struct {
		text   string
		common bool
	}{{"m", true}, {"me", true}, {"zz", true}, {"zz0", true}, {"meeting m", true}, {"metro m", false}, {"ze", false},
		{"meeting ze", false}, {"zeta m", false}} {
		for _, q := range searchCases(f, c.text) {
			r := &searchPaths{}
			f.s.searched = r.note
			if got, want := foundInPages(t, f.s, q, 10), foundToday(t, f.s, q); !slices.Equal(got, want) {
				t.Fatalf("%+v found %v, want %v", q, got, want)
			}
			if len(r.paths) == 0 || r.paths[0] != pathOwn {
				t.Fatalf("%+v took the paths %v, want the mail's own words first", q, r.paths)
			}
			if c.common && slices.ContainsFunc(r.paths, func(p string) bool { return p != pathOwn }) {
				t.Fatalf("%+v took the paths %v, want only the mail's own words", q, r.paths)
			}
			if c.common && slices.Max(r.candidates) > 60 {
				t.Fatalf("%+v read %v candidates per page", q, r.candidates)
			}
		}
	}
}

// A check of the mail's own words finds what the index finds: accents left out, any column, the
// body held.
func TestOwnWordsFindWhatTheIndexFinds(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Möte i morgon", minutes: 1}, msg{uid: 2, subject: "Ärende", minutes: 2},
		msg{uid: 3, subject: "Hej", from: "asa@example.org", minutes: 3}, msg{uid: 4, subject: "Lunch", minutes: 4},
		msg{uid: 5, subject: "ok", minutes: 5})
	f.must(f.s.SetBody(ctx, ids[3], []byte("Content-Type: text/plain\r\n\r\nmango och äpple"), BodyFacts{Read: true}))
	for _, text := range []string{"m", "mo", "mö", "a", "ä", "ar", "lu", "o", "x", "mor m", "äp"} {
		q := MailSearch{Text: text}
		r := &searchPaths{}
		f.s.searched = r.note
		if got, want := foundInPages(t, f.s, q, 2), foundToday(t, f.s, q); !slices.Equal(got, want) {
			t.Errorf("%q found %v, want %v", text, got, want)
		}
		if len(r.paths) == 0 || r.paths[0] != pathOwn {
			t.Errorf("%q took the paths %v", text, r.paths)
		}
	}
}

// A word in few messages takes its matches and sorts them by date: the same rows, read at once.
func TestSearchRareWordIsAPage(t *testing.T) {
	f := searchStore(t, 400)
	f.s.searchRare = 20
	for _, text := range []string{"zeta", "zeta meeting", "zz017"} {
		for _, q := range searchCases(f, text) {
			r := &searchPaths{}
			f.s.searched = r.note
			if got, want := foundInPages(t, f.s, q, 3), foundToday(t, f.s, q); !slices.Equal(got, want) {
				t.Fatalf("%+v found %v, want %v", q, got, want)
			}
			for i, p := range r.paths {
				if p != pathRare {
					t.Fatalf("%+v page %d took the %s path", q, i, p)
				}
			}
		}
	}
	// A word in none finds none, at once.
	if got := foundInPages(t, f.s, MailSearch{Text: "nowhere"}, 5); len(got) != 0 {
		t.Fatalf("found %v", got)
	}
}

// Where mail is kept encrypted, a word is found in the index or among the fingerprints
// (TestSearchWithASealerIsAPage: neither read message by message).
func TestSealedSearchFindsBoth(t *testing.T) {
	f, _ := sealedFixture(t, true)
	sealed := f.openedMessage(1, "bo@example.org")
	plain := f.upsert(f.inbox.ID, msg{uid: 2, subject: "zebrafinch sighting", from: "cy@example.org", minutes: 5})[0]
	f.upsert(f.inbox.ID, msg{uid: 3, subject: "lunch", minutes: 6})
	if got := f.found(MailSearch{Text: "zebrafinch"}); !slices.Equal(got, []model.MessageID{plain, sealed}) {
		t.Fatalf("found %v, want %v", got, []model.MessageID{plain, sealed})
	}
	if got := f.found(MailSearch{Text: "zebrafinch budget"}); !slices.Equal(got, []model.MessageID{sealed}) {
		t.Fatalf("found %v", got)
	}
}

// Suggestions read a bounded range of the vocabulary: the first terms of the prefix's range, by
// how many messages hold each; a word past that range is not offered, however common.
func TestSuggestByPrefixIsBounded(t *testing.T) {
	f := newFixture(t)
	var ms []msg
	uid := uint32(0)
	add := func(subject string, times int) {
		for range times {
			uid++
			ms = append(ms, msg{uid: uid, subject: subject})
		}
	}
	for i := range maxSuggestTerms + 50 {
		add(fmt.Sprintf("qv%03d", i), 1)
	}
	add("qv010", 3)
	add("qv020", 2)
	add(fmt.Sprintf("qv%03d", maxSuggestTerms+40), 9)
	f.upsert(f.inbox.ID, ms...)
	got, err := f.s.SuggestedWords(ctx, "qv", 2)
	f.must(err)
	if !slices.Equal(got, []string{"qv010", "qv020"}) {
		t.Fatalf("suggested %v", got)
	}
}

// toStore is a store of n messages sent to a few of twenty people each, every person always
// named alike, over two accounts' folders; "meeting" in most subjects.
func toStore(t *testing.T, n int) *fixture {
	t.Helper()
	f := newFixture(t)
	work := f.addAccount("Work", "anna@work.example", 1)
	folders := append(f.folders(f.account.ID), f.folders(work.ID)...)
	rnd := rand.New(rand.NewPCG(41, 42))
	people := make([]model.Address, 20)
	for i := range people {
		people[i] = model.Address{Name: fmt.Sprintf("Person%02d Family", i), Email: fmt.Sprintf("p%02d.x@example.org", i)}
	}
	// Two people get little mail: a search for them is rare.
	weight := func() model.Address {
		if rnd.IntN(40) == 0 {
			return people[18+rnd.IntN(2)]
		}
		return people[rnd.IntN(18)]
	}
	for i := range n {
		r := msg{uid: uint32(i + 1), minutes: float64(rnd.IntN(3000)), read: rnd.IntN(2) == 0, subject: "lunch"}.row()
		if rnd.IntN(10) != 0 {
			r.Subject = "meeting"
		}
		r.To = []model.Address{weight()}
		if rnd.IntN(3) == 0 {
			r.Cc = []model.Address{weight()}
		}
		if rnd.IntN(8) == 0 {
			r.EmailID = fmt.Sprintf("e%d", rnd.IntN(30))
		}
		_, err := f.s.UpsertMessages(ctx, folders[rnd.IntN(len(folders))].ID, []model.MessageRow{r})
		f.must(err)
	}
	return f
}

// foundToToday is what a search of to: values and words found before the people were kept: each
// value a recipient's whole address, or a part of a recipient's name or address in that message.
func foundToToday(t *testing.T, s *Store, q MailSearch) []model.MessageID {
	t.Helper()
	query, args := `SELECT m.id FROM message m WHERE true`, []any{}
	if q.Text != "" {
		match, _ := ftsQuery(q.Text)
		query, args = query+` AND m.id IN (SELECT rowid FROM message_fts WHERE message_fts MATCH ?)`, append(args, match)
	}
	for _, v := range q.To {
		if wholeAddress(v) {
			query += ` AND (EXISTS (SELECT 1 FROM json_each(m.to_json) j WHERE lower(json_extract(j.value, '$.email')) = ?)
				OR EXISTS (SELECT 1 FROM json_each(m.cc_json) j WHERE lower(json_extract(j.value, '$.email')) = ?))`
			args = append(args, strings.ToLower(v), strings.ToLower(v))
			continue
		}
		like := "%" + likeEscaped(v) + "%"
		query += ` AND (EXISTS (SELECT 1 FROM json_each(m.to_json) j WHERE json_extract(j.value, '$.name') LIKE ? ESCAPE '\'
			OR json_extract(j.value, '$.email') LIKE ? ESCAPE '\') OR EXISTS (SELECT 1 FROM json_each(m.cc_json) j
			WHERE json_extract(j.value, '$.name') LIKE ? ESCAPE '\' OR json_extract(j.value, '$.email') LIKE ? ESCAPE '\'))`
		args = append(args, like, like, like, like)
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

// A to: search finds its people first, then their mail: a part of a name or an address, or a
// whole address, finds what checking every message's recipients found; a person with little mail
// is read by their mail, one with much by the mail newest first, each message checked.
func TestToFragmentFindsWhatTodayFound(t *testing.T) {
	f := toStore(t, 600)
	f.s.searchRare = 40
	unread := true
	for _, c := range []struct {
		q    MailSearch
		path string
	}{
		{MailSearch{To: []string{"p18"}}, pathRare},
		{MailSearch{To: []string{"Person19"}}, pathRare},
		{MailSearch{To: []string{"p19.x@example.org"}}, pathRare},
		{MailSearch{To: []string{"p1"}, Unread: &unread}, ""},
		{MailSearch{To: []string{"family"}}, ""},
		{MailSearch{To: []string{"x@exa"}, Text: "meeting"}, ""},
		{MailSearch{To: []string{"p18"}, Text: "meeting"}, pathRare},
		{MailSearch{To: []string{"p0", "p1"}}, ""},
		{MailSearch{To: []string{"p03"}, Folders: []model.FolderID{f.inbox.ID}}, ""},
		{MailSearch{To: []string{"nobody"}}, ""},
	} {
		r := &searchPaths{}
		f.s.searched = r.note
		if got, want := foundInPages(t, f.s, c.q, 10), foundToToday(t, f.s, c.q); !slices.Equal(got, want) {
			t.Fatalf("%+v found %v, want %v", c.q, got, want)
		}
		for i, p := range r.paths {
			if c.path != "" && p != c.path {
				t.Fatalf("%+v page %d took the %s path, want %s", c.q, i, p, c.path)
			}
			if p == pathWalk {
				t.Fatalf("%+v page %d walked the mail without its people", c.q, i)
			}
		}
	}
	// Until the people are filled, the recipients are read from the messages: the same.
	refill(t, f.s)
	q := MailSearch{To: []string{"p18"}}
	if got, want := foundInPages(t, f.s, q, 10), foundToToday(t, f.s, q); !slices.Equal(got, want) {
		t.Fatalf("unfilled found %v, want %v", got, want)
	}
}

// A person named otherwise in older mail is found by a part of that older name too, on the rare
// path, as checking every message's recipients found them.
func TestToFragmentMatchesEveryNameGiven(t *testing.T) {
	f := toStore(t, 300)
	f.s.searchRare = 40
	old := msg{uid: 9001, minutes: 1, subject: "meeting"}.row()
	old.To = []model.Address{{Name: "Bobby Tables", Email: "p19.x@example.org"}}
	newer := msg{uid: 9002, minutes: 5000, subject: "meeting"}.row()
	newer.To = []model.Address{{Name: "Robert Tables", Email: "p19.x@example.org"}}
	_, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{old, newer})
	f.must(err)
	for _, again := range []bool{false, true} {
		if again {
			// Filled again from the messages, the older name is kept as well.
			refill(t, f.s)
			filled(t, f.s)
		}
		q := MailSearch{To: []string{"bobby"}}
		r := &searchPaths{}
		f.s.searched = r.note
		got, want := foundInPages(t, f.s, q, 10), foundToToday(t, f.s, q)
		if len(want) != 1 || !slices.Equal(got, want) {
			t.Fatalf("refilled %v: found %v, want %v", again, got, want)
		}
		if !slices.Equal(r.paths, []string{pathRare}) {
			t.Fatalf("refilled %v: paths %v", again, r.paths)
		}
	}
}

// ftsQuery is a search text as an FTS5 query: every word quoted, the last one a prefix; false
// when it has no words.
func ftsQuery(text string) (string, bool) {
	var words []string
	for _, w := range strings.FieldsFunc(truncate(text, maxQueryText), unicode.IsSpace) {
		w = strings.ReplaceAll(w, `"`, "")
		if w != "" {
			words = append(words, `"`+w+`"`)
		}
		if len(words) == maxQueryWords {
			break
		}
	}
	if len(words) == 0 {
		return "", false
	}
	words[len(words)-1] += "*"
	return strings.Join(words, " "), true
}
