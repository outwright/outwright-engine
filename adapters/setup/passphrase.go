// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"crypto/rand"
	_ "embed"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// effLargeWordList is the EFF large word list (7 776 words), by the Electronic Frontier Foundation,
// from https://www.eff.org/files/2016/07/18/eff_large_wordlist.txt, licensed under the Creative
// Commons Attribution 3.0 United States licence, https://creativecommons.org/licenses/by/3.0/us/;
// the same list the phone carries.
//
//go:embed eff_large_wordlist.txt
var effLargeWordList string

var wordList = sync.OnceValues(func() ([]string, error) {
	var words []string
	for _, line := range strings.FieldsFunc(effLargeWordList, func(r rune) bool { return r == '\n' || r == '\r' }) {
		columns := strings.FieldsFunc(line, func(r rune) bool { return r == '\t' || r == ' ' })
		if len(columns) != 2 {
			return nil, ErrMalformed
		}
		words = append(words, columns[1])
	}
	if len(words) != 7776 {
		return nil, ErrMalformed
	}
	return words, nil
})

var wordSet = sync.OnceValues(func() (map[string]bool, error) {
	words, err := wordList()
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(words))
	for _, w := range words {
		set[w] = true
	}
	return set, nil
})

// WordList is the passphrase's word list, the dice-number column stripped.
func WordList() ([]string, error) {
	words, err := wordList()
	return slices.Clone(words), err
}

// PassphraseWords is how many words a passphrase has.
const PassphraseWords = 6

// maxPassphraseBytes is the longest passphrase typed; more is no passphrase.
const maxPassphraseBytes = 1024

// Passphrase protects a setup file: six words from the list, about 77 bits, made for the owner, or
// any text the owner chose (see CheckStrength). Generating skips the list's four hyphenated words
// (drop-down, felt-tip, t-shirt, yo-yo), because the hyphen separates the words when typed.
// Printing it, or logging it with slog, shows none of it; Display is for the screen that shows it
// and the octets the encryption uses.
type Passphrase struct {
	text  string
	words []string // the list's words when it is six of them, else nil
	made  bool     // made by GeneratePassphrase, so random
}

// GeneratePassphrase is a new passphrase from a secure generator.
func GeneratePassphrase() (Passphrase, error) {
	words, err := wordList()
	if err != nil {
		return Passphrase{}, err
	}
	var list []string
	for _, w := range words {
		if !strings.Contains(w, "-") {
			list = append(list, w)
		}
	}
	chosen := make([]string, 0, PassphraseWords)
	for range PassphraseWords {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(list))))
		if err != nil {
			return Passphrase{}, ErrMalformed
		}
		chosen = append(chosen, list[n.Int64()])
	}
	return Passphrase{text: strings.Join(chosen, "-"), words: chosen, made: true}, nil
}

// ParsePassphrase reads what the owner typed. Six words of the list are read as the passphrase
// made for the owner: case, white space and hyphens between them do not matter. Anything else is
// the owner's own text, as typed but for the white space around it and its Unicode normalised
// (NFC), so a keyboard's way of composing a letter does not matter. Nothing, text that is not
// UTF-8 and more than 1 KiB are no passphrase.
func ParsePassphrase(typed string) (Passphrase, error) {
	if !utf8.ValidString(typed) {
		return Passphrase{}, ErrMalformed
	}
	typed = norm.NFC.String(strings.TrimSpace(typed))
	if typed == "" || len(typed) > maxPassphraseBytes {
		return Passphrase{}, ErrMalformed
	}
	if set, err := wordSet(); err == nil {
		parts := strings.FieldsFunc(strings.ToLower(typed), func(r rune) bool { return unicode.IsSpace(r) || r == '-' })
		if len(parts) == PassphraseWords && !slices.ContainsFunc(parts, func(w string) bool { return !set[w] }) {
			return Passphrase{text: strings.Join(parts, "-"), words: parts}, nil
		}
	}
	return Passphrase{text: typed}, nil
}

// Words is the passphrase's words, in lower case; none for the owner's own text.
func (p Passphrase) Words() []string { return slices.Clone(p.words) }

// Display is what the screen shows, and the octets the encryption uses: the words joined by
// hyphens, or the owner's own text.
func (p Passphrase) Display() string { return p.text }

// Equal is true when both are the same text.
func (p Passphrase) Equal(o Passphrase) bool { return p.text == o.text }

// IsZero is true for a passphrase that holds nothing.
func (p Passphrase) IsZero() bool { return p.text == "" }

func (p Passphrase) String() string { return "Passphrase(redacted)" }

// GoString keeps %#v from showing the words.
func (p Passphrase) GoString() string { return p.String() }

// LogValue keeps slog from showing the words.
func (p Passphrase) LogValue() slog.Value { return slog.StringValue(p.String()) }
