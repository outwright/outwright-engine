// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

// A search reads its page, not every match. Without words it walks the mail newest first, each
// folder of its scope by its date index, merged, the filters checked by SQLite as it goes. With
// words, how common they are is read from FTS5's own vocabulary (message_vocab): a search whose
// words few messages hold (searchRare) takes those messages and sorts them by date; one whose
// words many hold walks the mail newest first and checks each message against the index until the
// page is full, either through the index (a few terms each) or through the set of every match
// read once (a prefix of many terms), which are read first and sorted
// by date as rare words' when they are few together. A short last word, which starts
// many terms whose matches the vocabulary can only count by reading them all, walks the mail newest
// first and checks each group of messages by their own words (pathOwn) first; only when that walk
// reads a few pages without filling one is the vocabulary read. With a sealer, the mail kept
// encrypted is matched beside each of these by its fingerprints (searchsealed.go).

// The paths a search takes, as Store.searched is told.
const (
	// pathWalk is a search without words: the mail newest first.
	pathWalk = "walk"
	// pathRare is the matches of rare words, sorted by date.
	pathRare = "rare"
	// pathCheck is the mail newest first, each message checked through the index.
	pathCheck = "check"
	// pathSet is the mail newest first, each message checked against every match read once.
	pathSet = "set"
	// pathOwn is the mail newest first, each group of messages checked by its own words.
	pathOwn = "own"
)

// shortWord is the most characters of a last word searched by the mail's own words first.
const shortWord = 3

// ownPages is how many pages of messages a search by the mail's own words checks before it reads
// the vocabulary instead: its words are in less than a page in ownPages of the mail.
const ownPages = 4

// searchRare is the most matches a search sorts by date (Store.searchRare).
const searchRare = 2000

// rareShare is how much fewer than the mail held a rare search's matches are at most: read by
// their ids, they cost less than the walk.
const rareShare = 32

// maxVocabTerms is the most terms of a prefix's range read from the vocabulary: a search's last
// word is expanded into them when it starts no more, and suggestions are chosen among them.
const maxVocabTerms = 200

// maxSuggestTerms is the range suggestions are chosen in (SuggestedWords).
const maxSuggestTerms = maxVocabTerms

// seekCost is what a check through the index costs per term, against a match read whole: a
// seek in each term's list, which costs about as much as reading this many matches.
const seekCost = 20

// unknownDocs is a word's count the vocabulary cannot tell (a word the tokenizer may fold
// otherwise than the store does).
const unknownDocs = math.MaxInt

// textMatch is what a search's words match: the ids of the messages holding every word.
type textMatch struct {
	// set is a SELECT of one column, id, of every message holding every word; args its values.
	set  string
	args []any
	// docs is how many messages at most hold every word, as the vocabulary tells; unknownDocs
	// when it cannot tell.
	docs int
	// terms is how many terms a check of one message seeks; 0 when only the set can tell (a
	// prefix of many terms).
	terms int
	// none is a search no message can match: a word no message holds.
	none bool
	// sealed, with a sealer, is how the words match the mail kept encrypted, beside the index's
	// matches (set); nil without fingerprints of them.
	sealed *sealedMatch
}

// asciiWord is word lowercased when it is letters and digits of ASCII alone, which the index's
// tokenizer makes one term of, exactly so; false for any other word.
func asciiWord(word string) (string, bool) {
	b := []byte(word)
	for i, c := range b {
		switch {
		case c >= 'A' && c <= 'Z':
			b[i] = c + ('a' - 'A')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		default:
			return "", false
		}
	}
	return string(b), len(b) > 0
}

// withoutShortTerm is whether word's last term, as the index's tokenizer splits it, is short (at
// most shortest characters), and word without it: to:a ends in the short term a, and leaves to,
// whose matches are few, to be read first. A word of other characters than ASCII is one term.
func withoutShortTerm(word string, shortest int) (rest string, short bool) {
	for i := range len(word) {
		if word[i] >= utf8.RuneSelf {
			return "", utf8.RuneCountInString(word) <= shortest
		}
	}
	alnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' }
	end := len(word)
	for end > 0 && !alnum(word[end-1]) {
		end--
	}
	if end == 0 {
		return "", len(word) <= shortest
	}
	start := end
	for start > 0 && alnum(word[start-1]) {
		start--
	}
	if end-start > shortest {
		return "", false
	}
	rest = word[:start]
	for rest != "" && !alnum(rest[len(rest)-1]) {
		rest = rest[:len(rest)-1]
	}
	return rest, true
}

// wordDocs is how many messages hold the word at most, as the vocabulary tells: a word of ASCII is
// its terms as the tokenizer splits it (to:owner2 is to and owner2), and as many messages hold it
// as hold its rarest term (0 when no message holds one); for any other word, unknownDocs.
func (s *Store) wordDocs(ctx context.Context, q execer, word string) (int, error) {
	for i := range len(word) {
		if word[i] >= utf8.RuneSelf {
			return unknownDocs, nil
		}
	}
	terms := strings.FieldsFunc(strings.ToLower(word), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
	if len(terms) == 0 {
		return unknownDocs, nil
	}
	docs := unknownDocs
	for _, term := range terms {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(doc), 0) FROM message_vocab WHERE term = ?`, term).Scan(&n); err != nil {
			return 0, err
		}
		docs = min(docs, n)
	}
	return docs, nil
}

// prefixTerms are the terms of the vocabulary starting with token, with the messages holding
// each, at most maxVocabTerms+1 of them.
func prefixTerms(ctx context.Context, q execer, token string, most int) (terms []string, docs []int, err error) {
	rows, err := q.QueryContext(ctx, `SELECT term, doc FROM message_vocab WHERE term >= ?1 AND term < ?2 LIMIT ?3`,
		token, token+"\U0010FFFF", most)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, nil, err
		}
		terms, docs = append(terms, t), append(docs, n)
	}
	return terms, docs, rows.Err()
}

// ftsWords is text as an FTS5 expression of its words, every one quoted, the last a prefix, with
// how many messages hold them all at most and how many terms a check of one message seeks; whole,
// the last is a word like the others. A last word of ASCII is expanded into the terms it starts when they are no
// more than maxVocabTerms, so a check seeks each of them rather than reading every match of the
// prefix; with more, terms is 0. false when text has no words.
func (s *Store) ftsWords(ctx context.Context, q execer, text string, whole bool) (expr string, docs, terms int, ok bool, err error) {
	words := queryWords(text)
	if len(words) == 0 {
		return "", 0, 0, false, nil
	}
	docs = unknownDocs
	parts := make([]string, len(words))
	exact := words[:len(words)-1]
	if whole {
		exact = words
	}
	for i, w := range exact {
		n, err := s.wordDocs(ctx, q, w)
		if err != nil {
			return "", 0, 0, false, err
		}
		docs, terms, parts[i] = min(docs, n), terms+1, `"`+w+`"`
	}
	if whole {
		return strings.Join(parts, " AND "), docs, terms, true, nil
	}
	last := words[len(words)-1]
	parts[len(parts)-1] = `"` + last + `"*`
	token, ascii := asciiWord(last)
	if !ascii {
		// The index's own prefix, whose terms only the index can tell.
		return strings.Join(parts, " AND "), docs, 0, true, nil
	}
	expanded, counts, err := prefixTerms(ctx, q, token, maxVocabTerms+1)
	if err != nil {
		return "", 0, 0, false, err
	}
	if len(expanded) > maxVocabTerms {
		return strings.Join(parts, " AND "), docs, 0, true, nil
	}
	if len(expanded) == 0 {
		return strings.Join(parts, " AND "), 0, terms, true, nil
	}
	sum := 0
	quoted := make([]string, len(expanded))
	for i, term := range expanded {
		quoted[i], sum = `"`+term+`"`, sum+counts[i]
	}
	parts[len(parts)-1] = `(` + strings.Join(quoted, " OR ") + `)`
	return strings.Join(parts, " AND "), min(docs, sum), terms + len(expanded), true, nil
}

// searchPart is a value of a search matched by words: its text, the columns it is matched in (""
// for every column) and the fields of mail kept encrypted it is matched in.
type searchPart struct {
	text, columns string
	fields        []WordField
	// whole is a last word that is no prefix: what is left of one whose short last term was left
	// out (withoutShortTerm), its terms whole as written.
	whole bool
}

// searchParts are q's values matched by words.
func searchParts(q MailSearch) []searchPart {
	var parts []searchPart
	if strings.TrimSpace(q.Text) != "" {
		parts = append(parts, searchPart{text: q.Text, fields: []WordField{WordSubject, WordText}})
	}
	for _, v := range q.Subject[:min(len(q.Subject), maxSearchTerms)] {
		parts = append(parts, searchPart{text: v, columns: "subject", fields: []WordField{WordSubject}})
	}
	for _, v := range q.From[:min(len(q.From), maxSearchTerms)] {
		if !wholeAddress(strings.TrimSpace(v)) {
			// The sender's whole address is a condition of its own (filters); the sender is
			// never encrypted.
			parts = append(parts, searchPart{text: v, columns: "{sender_name sender_address}"})
		}
	}
	return parts
}

// termRune is whether r is part of a term to the index's tokenizer (unicode61): a letter, a digit
// or a mark; anything else separates terms.
func termRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) }

// queryWords are text's words as a search takes them: split at spaces, quotes and NULs dropped, words of
// no term left out, at most maxQueryWords.
func queryWords(text string) []string {
	var words []string
	for _, w := range strings.FieldsFunc(truncate(text, maxQueryText), unicode.IsSpace) {
		// A word of no letter or digit is no term to the index's tokenizer: it matches nothing,
		// and found nothing walks every message; it is left out, as a space is.
		// A quote would end the word's FTS5 string, and FTS5 ends it at a NUL too.
		if w = strings.NewReplacer(`"`, "", "\x00", "").Replace(w); strings.IndexFunc(w, termRune) >= 0 {
			words = append(words, w)
		}
		if len(words) == maxQueryWords {
			break
		}
	}
	return words
}

// ownWords is q's words as one FTS5 expression, every word quoted and each value's last a prefix
// as the index takes it, never expanded through the vocabulary, for a check of the mail's own words;
// short is whether a value's last word is short (at most shortest characters), so the vocabulary
// has many terms starting with it; false too when a value has no words (it matches nothing, as
// textMatch tells).
func ownWords(q MailSearch, shortest int) (expr string, short bool) {
	var exprs []string
	for _, p := range searchParts(q) {
		words := queryWords(p.text)
		if len(words) == 0 {
			return "", false
		}
		quoted := make([]string, len(words))
		for i, w := range words {
			quoted[i] = `"` + w + `"`
		}
		quoted[len(quoted)-1] += "*"
		e := "(" + strings.Join(quoted, " AND ") + ")"
		if p.columns != "" {
			e = p.columns + " : " + e
		}
		exprs = append(exprs, e)
		_, last := withoutShortTerm(words[len(words)-1], shortest)
		short = short || last
	}
	return strings.Join(exprs, " AND "), short
}

// textMatch is what the search's words match; false when it has no words (only filters). A value
// given with no words in it matches nothing (none).
//
// withoutShort leaves out each value's last word when it is short (Store.searchShort), a value
// left with none left out whole: what it matches holds more than the search finds, which a check of
// the mail's own words narrows; false when every value is left out.
func (s *Store) textMatch(ctx context.Context, q MailSearch, withoutShort bool) (textMatch, bool, error) {
	parts := searchParts(q)
	if withoutShort {
		kept := parts[:0]
		for _, p := range parts {
			words := queryWords(p.text)
			if len(words) > 0 {
				if rest, short := withoutShortTerm(words[len(words)-1], s.searchShort); short {
					words = words[:len(words)-1]
					if rest != "" {
						words, p.whole = append(words, rest), true
					}
				}
			}
			if len(words) > 0 {
				p.text = strings.Join(words, " ")
				kept = append(kept, p)
			}
		}
		parts = kept
	}
	if len(parts) == 0 {
		return textMatch{}, false, nil
	}
	m := textMatch{docs: unknownDocs}
	var exprs []string
	checkable := true
	for _, p := range parts {
		expr, docs, terms, ok, err := s.ftsWords(ctx, s.readDB(ctx), p.text, p.whole)
		if err != nil {
			return textMatch{}, false, err
		}
		if !ok {
			return textMatch{none: true}, true, nil
		}
		if p.columns != "" {
			expr = p.columns + " : (" + expr + ")"
		} else {
			expr = "(" + expr + ")"
		}
		exprs = append(exprs, expr)
		m.docs, m.terms = min(m.docs, docs), m.terms+terms
		checkable = checkable && terms > 0
	}
	if !checkable {
		m.terms = 0
	}
	m.set, m.args = `SELECT rowid AS id FROM message_fts WHERE message_fts MATCH ?`, []any{strings.Join(exprs, " AND ")}
	if s.seal != nil {
		// The mail kept encrypted beside the index's: its few holders of the words' fingerprints.
		m.sealed = sealedWords(s.seal, parts)
		if m.sealed != nil {
			holders, err := s.sealedHolders(ctx, m.sealed, s.searchRare+1)
			if err != nil {
				return textMatch{}, false, err
			}
			if m.docs != unknownDocs {
				m.docs += len(holders)
			}
		}
	}
	m.none = m.docs == 0
	return m, true, nil
}

// findMail is FindMail: a page of what q finds, newest first, older than before.
func (s *Store) findMail(ctx context.Context, q MailSearch, before Cursor, limit int) ([]model.MessageRow, error) {
	limit = clampLimit(limit, maxRows)
	if limit == 0 {
		return nil, nil
	}
	people, err := fillDone(ctx, s.readDB(ctx), fillPeople)
	if err != nil {
		return nil, err
	}
	filters, filterArgs := q.filters(!people)
	if len(q.Folders) == 0 {
		// A mail in two folders is found once, unless the search is in folders of the owner's
		// choice, where the copy there is the one.
		copies, err := fillDone(ctx, s.readDB(ctx), fillCopies)
		if err != nil {
			return nil, err
		}
		if copies {
			filters = append(filters, "m.extra_copy = 0")
		} else {
			filters = append(filters, oneCopyCondition)
		}
	}
	var held int64
	if err := s.readDB(ctx).QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM message`).Scan(&held); err != nil {
		return nil, err
	}
	var sources []mailSource
	if people {
		// The recipients first: their people tell their mail at once.
		for _, v := range q.To[:min(len(q.To), maxSearchTerms)] {
			src, none, err := s.recipientSource(ctx, v)
			if err != nil {
				return nil, err
			}
			if none {
				return nil, nil
			}
			sources = append(sources, src)
		}
	}
	keys := q.peopleKeys()
	if len(q.People) > 0 && len(keys) == 0 {
		// People named, none of them by a whole address: no one's mail.
		return nil, nil
	}
	if people && len(keys) > 0 {
		sources = append(sources, s.peopleSource(ctx, keys, q.peopleRoles()))
	}
	if expr, short := ownWords(q, s.searchShort); short {
		// A short last word: the mail's own words first; when they fill no page in a few, the
		// other words' matches checked by the mail's own words; the vocabulary only without them.
		// Other words few messages hold are read first, never the walk. The mail kept encrypted is
		// checked by its fingerprints beside its own words.
		var sealed *sealedMatch
		if s.seal != nil {
			sealed = sealedWords(s.seal, searchParts(q))
		}
		own := s.withSealed(ctx, s.ownWordSource(ctx, expr), sealed)
		others, words, err := s.textMatch(ctx, q, true)
		if err != nil {
			return nil, err
		}
		if words && others.none {
			return nil, nil
		}
		if !words || others.docs > s.searchRare {
			ids, complete, err := s.findIn(ctx, q, append(slices.Clone(sources), own), held, filters, filterArgs, before, limit, ownPages*limit)
			if err != nil {
				return nil, err
			}
			if complete {
				return s.foundRows(ctx, ids)
			}
		}
		if words {
			ids, _, err := s.findIn(ctx, q, append(sources, s.wordSource(ctx, others, held, limit), own), held, filters, filterArgs, before, limit, 0)
			if err != nil {
				return nil, err
			}
			return s.foundRows(ctx, ids)
		}
	}
	m, words, err := s.textMatch(ctx, q, false)
	if err != nil {
		return nil, err
	}
	if words && m.none {
		return nil, nil
	}
	if words {
		sources = append(sources, s.wordSource(ctx, m, held, limit))
	}
	ids, _, err := s.findIn(ctx, q, sources, held, filters, filterArgs, before, limit, 0)
	if err != nil {
		return nil, err
	}
	return s.foundRows(ctx, ids)
}

// findIn is the page of what q finds through its sources: among the ids q gives, the mail walked
// when no source names it, else findBySources. most, when not 0, is the most messages a walk
// checks; complete is false when the walk stopped there with the page not full.
func (s *Store) findIn(ctx context.Context, q MailSearch, sources []mailSource, held int64, filters []string,
	filterArgs []any, before Cursor, limit, most int) (ids []int64, complete bool, err error) {
	switch {
	case len(q.IDs) > 0:
		given := make([]int64, 0, min(len(q.IDs), maxSearchScope))
		for _, id := range q.IDs[:min(len(q.IDs), maxSearchScope)] {
			given = append(given, int64(id))
		}
		if given, err = checkAll(sources, given, -1); err != nil {
			return nil, false, err
		}
		ids, err = s.findAmongMatches(ctx, q, given, filters, filterArgs, before, limit)
		return ids, true, err
	case len(sources) == 0:
		return s.findWalking(ctx, q, filters, filterArgs, before, limit, nil, 1, pathWalk, most)
	default:
		return s.findBySources(ctx, q, sources, held, filters, filterArgs, before, limit, most)
	}
}

// mailSource is a part of a search that names its mail apart from the filters: its words, or a
// recipient.
type mailSource struct {
	// rare is whether its matches may be few, and worth reading (matches).
	rare bool
	// matches are up to n of the messages it holds, in no order; with loose, more than it holds,
	// which its check narrows.
	matches func(n int) ([]int64, error)
	loose   bool
	// check is those of ids it holds, in their order.
	check func(ids []int64) ([]int64, error)
	// share is the part of the mail it is expected to hold, 1 when unknown.
	share float64
	// path is the path of a walk it checks.
	path string
}

// checkAll is ids each source holds, all sources but the one at skip (-1 for none).
func checkAll(sources []mailSource, ids []int64, skip int) ([]int64, error) {
	for i, src := range sources {
		if i == skip || len(ids) == 0 {
			continue
		}
		var err error
		if ids, err = src.check(ids); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// findBySources is findMail of a search whose words or recipients name its mail: a source with
// few matches has them read and sorted by date, the others checking each; else the mail is walked
// newest first, each message checked by every source.
func (s *Store) findBySources(ctx context.Context, q MailSearch, sources []mailSource, held int64, filters []string,
	filterArgs []any, before Cursor, limit, most int) ([]int64, bool, error) {
	// Rare: few matches, and few beside the mail, each read by its id costing a few pages.
	rare := int(min(int64(s.searchRare), max(held/rareShare, 1)))
	for i, src := range sources {
		if !src.rare {
			continue
		}
		matches, err := src.matches(rare + 1)
		if err != nil {
			return nil, false, err
		}
		if len(matches) <= rare {
			skip := i
			if src.loose {
				skip = -1
			}
			if matches, err = checkAll(sources, matches, skip); err != nil {
				return nil, false, err
			}
			ids, err := s.findAmongMatches(ctx, q, matches, filters, filterArgs, before, limit)
			return ids, true, err
		}
	}
	density, path := 1.0, pathCheck
	for _, src := range sources {
		density = min(density, src.share)
		if src.path != pathCheck {
			path = src.path
		}
	}
	check := func(ids []int64) ([]int64, error) { return checkAll(sources, ids, -1) }
	return s.findWalking(ctx, q, filters, filterArgs, before, limit, check, density, path, most)
}

// wordSource is the search's words as a source: its matches the index's, checked through the
// index (a few terms each) or against every match read once, whichever costs less.
func (s *Store) wordSource(ctx context.Context, m textMatch, held int64, limit int) mailSource {
	src := mailSource{
		rare: m.docs <= s.searchRare || m.docs == unknownDocs,
		matches: func(n int) ([]int64, error) {
			return idColumn(ctx, s.readDB(ctx), `SELECT id FROM (`+m.set+`) LIMIT ?`, append(slices.Clone(m.args), n)...)
		},
		share: 1,
	}
	if m.terms > 0 && checkCheaper(m, held, limit) {
		src.share, src.path = share(m, held), pathCheck
		src.check = func(candidates []int64) ([]int64, error) {
			return idColumn(ctx, s.readDB(ctx), `SELECT id FROM (`+m.set+`) WHERE id IN (`+placeholders(len(candidates))+`)`,
				append(slices.Clone(m.args), int64s(candidates)...)...)
		}
		return s.withSealed(ctx, src, m.sealed)
	}
	// Its matches are read whole for the check: read first, up to a rare search's, they are the
	// page's when they are few, whatever the vocabulary told of each word (two common words that
	// rarely meet), and never read again when they are all.
	var set map[int64]bool
	keep := func(matches []int64) {
		set = make(map[int64]bool, len(matches))
		for _, id := range matches {
			set[id] = true
		}
	}
	src.rare, src.path = true, pathSet
	src.matches = func(n int) ([]int64, error) {
		matches, err := idColumn(ctx, s.readDB(ctx), `SELECT id FROM (`+m.set+`) LIMIT ?`, append(slices.Clone(m.args), n)...)
		if err == nil && len(matches) < n {
			keep(matches)
		}
		return matches, err
	}
	src.check = func(candidates []int64) ([]int64, error) {
		if set == nil {
			matches, err := idColumn(ctx, s.readDB(ctx), m.set, m.args...)
			if err != nil {
				return nil, err
			}
			keep(matches)
		}
		return slices.DeleteFunc(candidates, func(id int64) bool { return !set[id] }), nil
	}
	return s.withSealed(ctx, src, m.sealed)
}

// withSealed is src with the mail kept encrypted that sealed matches beside it: its matches those of
// src and the few of the fingerprints', its check src's and the fingerprints' of the candidates
// that have any. Without fingerprints (nil) it is src.
func (s *Store) withSealed(ctx context.Context, src mailSource, sealed *sealedMatch) mailSource {
	if sealed == nil {
		return src
	}
	plainMatches, plainCheck := src.matches, src.check
	if plainMatches != nil {
		src.matches = func(n int) ([]int64, error) {
			matches, err := plainMatches(n)
			if err != nil || len(matches) >= n {
				return matches, err
			}
			more, err := s.sealedMatches(ctx, sealed, n)
			return union(matches, more), err
		}
	}
	src.check = func(candidates []int64) ([]int64, error) {
		kept, err := plainCheck(slices.Clone(candidates))
		if err != nil {
			return nil, err
		}
		more, err := s.sealedCheck(ctx, sealed, candidates)
		if err != nil || len(more) == 0 {
			return kept, err
		}
		in := make(map[int64]bool, len(kept)+len(more))
		for _, id := range union(kept, more) {
			in[id] = true
		}
		return slices.DeleteFunc(candidates, func(id int64) bool { return !in[id] }), nil
	}
	return src
}

// scratchSchema is the name of a connection's own database in memory that holds its scratch index.
const scratchSchema = "scratch"

// ScratchSearchAttach is the statement that gives a connection its database in memory for the
// scratch index (scratchSchema): never a file, so the words it holds never reach the disk, as the
// temporary schema's may (SQLite spills it to a temporary file).
const ScratchSearchAttach = `ATTACH DATABASE ':memory:' AS ` + scratchSchema

// ScratchSearchIndex is the statement that makes a connection's scratch index: an FTS5 table of
// the search index's columns and tokenizer (message_fts) in the connection's own database in memory
// (ScratchSearchAttach), which holds a group of messages' search entries while their own words are
// checked, never more.
const ScratchSearchIndex = `CREATE VIRTUAL TABLE IF NOT EXISTS ` + scratchSchema + `.search_check USING fts5(
	subject, sender_name, sender_address, preview, body, tokenize = 'unicode61 remove_diacritics 2')`

// scratchSearch readies conn's scratch index: its database in memory attached, once per
// connection (a connection without it fails to make the index there), and the index made in it.
func scratchSearch(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, ScratchSearchIndex); err == nil {
		return nil
	}
	if _, err := conn.ExecContext(ctx, ScratchSearchAttach); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, ScratchSearchIndex)
	return err
}

// ownWordSource is the search's words (expr, as ownWords makes it) as a source checked by the
// mail's own words: each group's search entries are put in the scratch index and matched there,
// so a check costs the group's words, whatever the vocabulary holds.
func (s *Store) ownWordSource(ctx context.Context, expr string) mailSource {
	return mailSource{share: 1, path: pathOwn, check: func(ids []int64) ([]int64, error) {
		conn, err := s.readDB(ctx).Conn(ctx)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if err := scratchSearch(ctx, conn); err != nil {
			return nil, err
		}
		empty := func() error {
			_, err := conn.ExecContext(context.WithoutCancel(ctx), `DELETE FROM scratch.search_check`)
			return err
		}
		if err := empty(); err != nil {
			return nil, err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO scratch.search_check (rowid, subject, sender_name, sender_address, preview, body)
			SELECT rowid, subject, sender_name, sender_address, preview, body FROM main.message_fts WHERE rowid IN (`+
			placeholders(len(ids))+`)`, int64s(ids)...); err != nil {
			return nil, errors.Join(err, empty())
		}
		matched, err := idColumn(ctx, conn, `SELECT rowid FROM scratch.search_check WHERE search_check MATCH ?`, expr)
		if err := errors.Join(err, empty()); err != nil {
			return nil, err
		}
		in := make(map[int64]bool, len(matched))
		for _, id := range matched {
			in[id] = true
		}
		return slices.DeleteFunc(ids, func(id int64) bool { return !in[id] }), nil
	}}
}

// maxRecipientPeople is the most people a to: value is read through; one naming more is checked
// message by message.
const maxRecipientPeople = 1000

// recipientSource is a to: value as a source: a whole address, or a part of a name or an address.
// Its people are found first (person by address, person_name by every name they were given), and their mail read
// through person_message; each message is checked by its own recipients, as the value matched
// before the people were kept. none is a value that names no one.
func (s *Store) recipientSource(ctx context.Context, value string) (src mailSource, none bool, err error) {
	v := truncate(strings.TrimSpace(value), maxQueryText)
	whole := wholeAddress(v)
	var addresses []string
	if whole {
		addresses = []string{personKey(v)}
	} else {
		like := "%" + likeEscaped(v) + "%"
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT address FROM person WHERE address LIKE ?1 ESCAPE '\'
			UNION SELECT address FROM person_name WHERE name LIKE ?1 ESCAPE '\' LIMIT ?2`, like, maxRecipientPeople+1)
		if err != nil {
			return mailSource{}, false, err
		}
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				rows.Close()
				return mailSource{}, false, err
			}
			addresses = append(addresses, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return mailSource{}, false, err
		}
		if len(addresses) == 0 {
			return mailSource{}, true, nil
		}
	}
	// Loose: a person's mail is every message naming them, not only those naming them as v does.
	src = mailSource{rare: len(addresses) <= maxRecipientPeople, loose: true, share: 1, path: pathCheck}
	src.matches = func(n int) ([]int64, error) {
		return idColumn(ctx, s.readDB(ctx), `SELECT DISTINCT message FROM person_message WHERE address IN (`+placeholders(len(addresses))+`)
			AND role & 2 != 0 LIMIT ?`, append(anys(addresses), n)...)
	}
	src.check = func(ids []int64) ([]int64, error) {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, to_json, cc_json FROM message WHERE id IN (`+placeholders(len(ids))+`)`, int64s(ids)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		kept := map[int64]bool{}
		for rows.Next() {
			var id int64
			var to, cc string
			if err := rows.Scan(&id, &to, &cc); err != nil {
				return nil, err
			}
			if recipientMatches(v, whole, decodeAddresses(to)) || recipientMatches(v, whole, decodeAddresses(cc)) {
				kept[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return slices.DeleteFunc(ids, func(id int64) bool { return !kept[id] }), nil
	}
	return src, false, nil
}

// recipientMatches is whether one of list is the recipient v names: its whole address (A to Z in
// any case), or else a part of its name or address, as SQL's LIKE matches (A to Z in any case).
func recipientMatches(v string, whole bool, list []model.Address) bool {
	for _, a := range list {
		if whole && asciiFold(a.Email) == asciiFold(v) ||
			!whole && (strings.Contains(asciiFold(a.Email), asciiFold(v)) || a.Name != "" && strings.Contains(asciiFold(a.Name), asciiFold(v))) {
			return true
		}
	}
	return false
}

// asciiFold is text with A to Z lowercased, as SQLite's lower() and LIKE fold it.
func asciiFold(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

// anys are strings as statement values.
func anys(list []string) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}

// maxCheckGroup is the most messages one check through the index takes.
const maxCheckGroup = 256

// share is the part of the held mail the words are in, at most all of it, as the vocabulary
// tells (an upper bound: the sum of a prefix's terms counts a message once per term).
func share(m textMatch, held int64) float64 {
	if held <= 0 || m.docs == unknownDocs {
		return 1
	}
	return min(1, max(float64(m.docs)/float64(held), 1/float64(maxCheckGroup)))
}

// checkCheaper is whether checking each message through the index costs less than reading every
// match: the messages a page reads (as many as the held mail holds for each match) times the terms
// each check seeks, against the matches.
func checkCheaper(m textMatch, held int64, limit int) bool {
	if m.docs == unknownDocs || m.docs == 0 {
		return false
	}
	candidates := float64(limit) * float64(held) / float64(m.docs)
	return candidates*float64(m.terms)*seekCost < float64(m.docs)
}

// findAmongMatches is the page of the messages given (a rare search's matches) the filters keep,
// newest first, older than before.
func (s *Store) findAmongMatches(ctx context.Context, q MailSearch, matches []int64, filters []string, filterArgs []any,
	before Cursor, limit int) ([]int64, error) {
	s.tellSearched(pathRare, len(matches))
	if len(matches) == 0 {
		return nil, nil
	}
	conditions, args := scopeConditions(q)
	conditions, args = append(conditions, filters...), append(args, filterArgs...)
	conditions = append(conditions, "m.id IN ("+placeholders(len(matches))+")")
	args = append(args, int64s(matches)...)
	if c, a := cursorCondition(before); c != "" {
		conditions, args = append(conditions, c), append(args, a...)
	}
	return idColumn(ctx, s.readDB(ctx), `SELECT m.id FROM message m WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY m.date DESC, m.id DESC LIMIT ?`, append(args, limit)...)
}

// scopeConditions are the accounts and folders q is narrowed to, as conditions on message m.
func scopeConditions(q MailSearch) ([]string, []any) {
	var sql []string
	var args []any
	if n := min(len(q.Accounts), maxSearchScope); n > 0 {
		sql = append(sql, "m.account IN ("+placeholders(n)+")")
		for _, a := range q.Accounts[:n] {
			args = append(args, string(a))
		}
	}
	if n := min(len(q.Folders), maxSearchScope); n > 0 {
		sql = append(sql, "m.folder IN ("+placeholders(n)+")")
		for _, f := range q.Folders[:n] {
			args = append(args, int64(f))
		}
	}
	// Junk is never searched, nor an account being removed.
	sql = append(sql, "m.folder NOT IN (SELECT id FROM folder WHERE kind = 'junk')", "m.account NOT IN "+hiddenAccounts)
	return sql, args
}

// cursorCondition is the condition of the mail older than before, none for the zero cursor.
func cursorCondition(before Cursor) (string, []any) {
	if before.Date.IsZero() && before.ID == 0 {
		return "", nil
	}
	at := before.Date.UnixNano()
	return "(m.date < ? OR (m.date = ? AND m.id < ?))", []any{at, at, int64(before.ID)}
}

// tellSearched tells Store.searched, when set, the page's path and the candidates it read.
func (s *Store) tellSearched(path string, candidates int) {
	if s.searched != nil {
		s.searched(path, candidates)
	}
}

// scopeFolders are the folders a search walks: those given, else those of the accounts given (or
// every account's), only Inboxes for Focused or Other.
func (s *Store) scopeFolders(ctx context.Context, q MailSearch) ([]int64, error) {
	conditions, args := []string{"true"}, []any{}
	if n := min(len(q.Accounts), maxSearchScope); n > 0 {
		conditions = append(conditions, "account IN ("+placeholders(n)+")")
		for _, a := range q.Accounts[:n] {
			args = append(args, string(a))
		}
	}
	if n := min(len(q.Folders), maxSearchScope); n > 0 {
		conditions = append(conditions, "id IN ("+placeholders(n)+")")
		for _, f := range q.Folders[:n] {
			args = append(args, int64(f))
		}
	}
	if q.Class != "" {
		conditions = append(conditions, "kind = 'inbox'")
	}
	// Junk is never searched, nor an account being removed.
	conditions = append(conditions, "kind != 'junk'", "account NOT IN "+hiddenAccounts)
	return idColumn(ctx, s.readDB(ctx), `SELECT id FROM folder WHERE `+strings.Join(conditions, " AND ")+` ORDER BY id LIMIT ?`,
		append(args, maxFolders)...)
}

// folderStream is one folder's mail the filters keep, newest first, read a few rows at a time.
type folderStream struct {
	folder int64
	buf    []dated
	next   Cursor
	more   bool
	size   int
}

// dated is a message's id and date.
type dated struct{ id, date int64 }

func (d dated) newer(e dated) bool { return d.date > e.date || d.date == e.date && d.id > e.id }

// maxStreamRead is the most rows one read of a folder's stream takes.
const maxStreamRead = 512

// findWalking walks the mail of q's folders newest first, older than before, keeping what the
// filters keep and, when check is set, what check keeps of each group read (sized by density, the
// share of the mail check is expected to keep); until the page is full, or (most, when not 0) once
// most messages are read, when it is not complete.
func (s *Store) findWalking(ctx context.Context, q MailSearch, filters []string, filterArgs []any, before Cursor,
	limit int, check func([]int64) ([]int64, error), density float64, path string, most int) ([]int64, bool, error) {
	folders, err := s.scopeFolders(ctx, q)
	if err != nil {
		return nil, false, err
	}
	first := limit
	if len(folders) > 1 {
		first = min(limit, 8)
	}
	streams := make([]*folderStream, len(folders))
	for i, f := range folders {
		streams[i] = &folderStream{folder: f, next: before, more: true, size: first}
	}
	where := ""
	if len(filters) > 0 {
		where = " AND " + strings.Join(filters, " AND ")
	}
	refill := func(st *folderStream) error {
		c, a := cursorCondition(st.next)
		if c != "" {
			c = " AND " + c
		}
		args := append(append(append([]any{st.folder}, a...), filterArgs...), st.size)
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT m.id, m.date FROM message m WHERE m.folder = ?`+c+where+`
			ORDER BY m.date DESC, m.id DESC LIMIT ?`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var d dated
			if err := rows.Scan(&d.id, &d.date); err != nil {
				return err
			}
			st.buf, n = append(st.buf, d), n+1
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if n < st.size {
			st.more = false
		} else {
			last := st.buf[len(st.buf)-1]
			st.next = Cursor{Date: time.Unix(0, last.date).UTC(), ID: model.MessageID(last.id)}
		}
		st.size = min(st.size*2, maxStreamRead)
		return nil
	}
	// next is the newest message of every stream's, or false when all are done.
	next := func() (dated, bool, error) {
		var best *folderStream
		for _, st := range streams {
			if len(st.buf) == 0 && st.more {
				if err := refill(st); err != nil {
					return dated{}, false, err
				}
			}
			if len(st.buf) > 0 && (best == nil || st.buf[0].newer(best.buf[0])) {
				best = st
			}
		}
		if best == nil {
			return dated{}, false, nil
		}
		d := best.buf[0]
		best.buf = best.buf[1:]
		return d, true, nil
	}
	var out []int64
	candidates := 0
	for len(out) < limit {
		if most > 0 && candidates >= most {
			s.tellSearched(path, candidates)
			return out, false, nil
		}
		group := make([]int64, 0, limit)
		want := limit - len(out)
		if check != nil {
			// As many as the page needs at the share of the mail the words are in, a few more:
			// each one checked costs a seek per term.
			want = min(int(float64(want)/density)+want/8+4, maxCheckGroup)
		}
		for len(group) < want {
			d, ok, err := next()
			if err != nil {
				return nil, false, err
			}
			if !ok {
				break
			}
			group = append(group, d.id)
		}
		if len(group) == 0 {
			break
		}
		candidates += len(group)
		kept := group
		if check != nil {
			matched, err := check(slices.Clone(group))
			if err != nil {
				return nil, false, err
			}
			in := make(map[int64]bool, len(matched))
			for _, id := range matched {
				in[id] = true
			}
			kept = slices.DeleteFunc(group, func(id int64) bool { return !in[id] })
		}
		out = append(out, kept[:min(len(kept), limit-len(out))]...)
		if len(group) < want {
			break
		}
	}
	s.tellSearched(path, candidates)
	return out, true, nil
}

// foundRows are the rows of the messages ids, in that order, each with how many messages its
// thread has in its account (a mail kept in several folders counted once).
func (s *Store) foundRows(ctx context.Context, ids []int64) ([]model.MessageRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+messageColumns+`, 1 FROM message m WHERE m.id IN (`+placeholders(len(ids))+`)
		ORDER BY m.date DESC, m.id DESC`, int64s(ids)...)
	if err != nil {
		return nil, err
	}
	out, err := scanMessages(rows, s.seal)
	if err != nil {
		return nil, err
	}
	threads := map[model.AccountID][]string{}
	for _, r := range out {
		threads[r.Account] = append(threads[r.Account], string(r.Thread))
	}
	counts := map[[2]string]int{}
	for account, list := range threads {
		slices.Sort(list)
		list = slices.Compact(list)
		args := make([]any, 0, len(list)+1)
		args = append(args, string(account))
		for _, t := range list {
			args = append(args, t)
		}
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT thread, COUNT(DISTINCT CASE WHEN email_id = '' THEN 'row:' || id ELSE email_id END)
			FROM message WHERE account = ? AND thread IN (`+placeholders(len(list))+`) GROUP BY thread`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var thread string
			var n int
			if err := rows.Scan(&thread, &n); err != nil {
				rows.Close()
				return nil, err
			}
			counts[[2]string{string(account), thread}] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for i := range out {
		out[i].ThreadCount = max(1, counts[[2]string{string(out[i].Account), string(out[i].Thread)}])
	}
	return out, nil
}

// idColumn is the first column of a query's rows, as ids.
func idColumn(ctx context.Context, q execer, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// int64s are ids as statement values.
func int64s(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
