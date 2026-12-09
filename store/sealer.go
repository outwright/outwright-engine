// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"strings"
	"unicode"
)

// Sealer stores what was decrypted encrypted, under a key held only on this device, and makes the
// fingerprints search finds it by. The full build sets one (SetSealer); the open build, which
// decrypts nothing, sets none. Decrypted mail is never stored decrypted (docs/architecture.md).
type Sealer interface {
	// Seal encrypts one value of row, bound to it.
	Seal(row int64, plain []byte) ([]byte, error)
	// Open is the value Seal made for row; not ok when it cannot be read (no key, another
	// device's key, damaged), and the store then treats it as missing.
	Open(row int64, sealed []byte) ([]byte, bool)
	// Words are the fingerprints of text's words (SearchWords), each tagged by field.
	Words(field WordField, text string) [][]byte
	// Indexes is whether new fingerprints are made now (Plus holds Search in encrypted mail).
	Indexes() bool
}

// WordField is where a fingerprinted word came from, so subject: matches only a subject's words.
type WordField byte

// The fields.
const (
	WordSubject WordField = 1
	WordText    WordField = 2
)

// SetSealer is the sealer the store keeps decrypted values with; nil is none.
func (s *Store) SetSealer(x Sealer) { s.seal = x }

// SearchWords are text's words as the search index splits and folds them (unicode61,
// remove_diacritics 2): runs of letters and digits, lowercase, without accents, each once.
func SearchWords(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(folded(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}
