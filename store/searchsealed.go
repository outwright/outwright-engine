// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"slices"
)

// With a sealer, a message kept encrypted holds in the search index only what is not protected
// (its sender and outer subject) and its protected words as fingerprints of whole words
// (sealed_word). A search's word matches a message when the index holds it there (the last word by
// its start) or its fingerprints hold every part of it; every word must match. A message without
// fingerprints is matched by the index alone, so the search's matches are the index's for all its
// words, as without a sealer, and beside them those of the few messages with fingerprints of its
// words, each checked word by word: neither part reads more than its own matches.

// sealedMatch is a search's words as the mail kept encrypted is matched by them.
type sealedMatch struct {
	words []sealedWord
	// every is every fingerprint of every word, of the fields each is matched in.
	every []any
}

// sealedWord is one word of a search: its FTS5 expression (in its value's columns, the last word of
// a value a prefix) and the fingerprints of each of its parts (SearchWords), every part to be held.
type sealedWord struct {
	fts   string
	parts [][]any
}

// sealedWords are the words of a search's parts as the mail kept encrypted is matched by them; nil
// when the sealer makes no fingerprint of them (none of its values is matched in a protected field,
// or the key is away), so only the index matches.
func sealedWords(x Sealer, parts []searchPart) *sealedMatch {
	m := &sealedMatch{}
	for _, p := range parts {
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
			word := sealedWord{fts: columns + "(" + fts + ")"}
			for _, part := range SearchWords(w) {
				var hashes []any
				for _, f := range p.fields {
					for _, h := range x.Words(f, part) {
						hashes = append(hashes, h)
					}
				}
				if len(hashes) > 0 {
					word.parts = append(word.parts, hashes)
					m.every = append(m.every, hashes...)
				}
			}
			m.words = append(m.words, word)
		}
	}
	if len(m.every) == 0 {
		return nil
	}
	return m
}

// sealedHolders are up to n messages whose fingerprints hold a part of a word of m: every message
// m matches beyond the index's matches is among them.
func (s *Store) sealedHolders(ctx context.Context, m *sealedMatch, n int) ([]int64, error) {
	if m == nil {
		return nil, nil
	}
	return idColumn(ctx, s.readDB(ctx), `SELECT DISTINCT message FROM sealed_word WHERE word IN (`+placeholders(len(m.every))+`) LIMIT ?`,
		append(slices.Clone(m.every), n)...)
}

// sealedCheck is those of ids, in their order, that have fingerprints and match every word of m,
// each by the index or by its fingerprints.
func (s *Store) sealedCheck(ctx context.Context, m *sealedMatch, ids []int64) ([]int64, error) {
	if m == nil || len(ids) == 0 {
		return nil, nil
	}
	held, err := idColumn(ctx, s.readDB(ctx), `SELECT DISTINCT message FROM sealed_word WHERE message IN (`+placeholders(len(ids))+`)`, int64s(ids)...)
	if err != nil || len(held) == 0 {
		return nil, err
	}
	keep := make(map[int64]bool, len(held))
	for _, id := range held {
		keep[id] = true
	}
	for _, w := range m.words {
		in := map[int64]bool{}
		indexed, err := idColumn(ctx, s.readDB(ctx), `SELECT rowid FROM message_fts WHERE message_fts MATCH ? AND rowid IN (`+
			placeholders(len(held))+`)`, append([]any{w.fts}, int64s(held)...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range indexed {
			in[id] = true
		}
		if len(w.parts) > 0 {
			parts := map[int64]int{}
			for _, hashes := range w.parts {
				got, err := idColumn(ctx, s.readDB(ctx), `SELECT DISTINCT message FROM sealed_word WHERE word IN (`+placeholders(len(hashes))+
					`) AND message IN (`+placeholders(len(held))+`)`, append(slices.Clone(hashes), int64s(held)...)...)
				if err != nil {
					return nil, err
				}
				for _, id := range got {
					parts[id]++
				}
			}
			for id, n := range parts {
				if n == len(w.parts) {
					in[id] = true
				}
			}
		}
		for id := range keep {
			if !in[id] {
				delete(keep, id)
			}
		}
		if len(keep) == 0 {
			return nil, nil
		}
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return !keep[id] }), nil
}

// sealedMatches are the messages m matches through their fingerprints, in no order, when fewer
// than n messages hold a fingerprint of its words; else n of those (unchecked, more than it may
// match), so a caller asking for n+1 to know whether it has them all knows it has not.
func (s *Store) sealedMatches(ctx context.Context, m *sealedMatch, n int) ([]int64, error) {
	holders, err := s.sealedHolders(ctx, m, n)
	if err != nil || len(holders) >= n {
		return holders, err
	}
	return s.sealedCheck(ctx, m, holders)
}

// union is a's ids and those of b not in a, a's order first.
func union(a, b []int64) []int64 {
	if len(b) == 0 {
		return a
	}
	seen := make(map[int64]bool, len(a))
	for _, id := range a {
		seen[id] = true
	}
	for _, id := range b {
		if !seen[id] {
			seen[id] = true
			a = append(a, id)
		}
	}
	return a
}
