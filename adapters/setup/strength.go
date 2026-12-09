// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"math"
	"strings"
	"unicode"
)

// minimumBits is the least a passphrase of the owner's own must be worth. It is low on purpose: a
// setup file is kept on the owner's own devices, so someone guessing at it has first taken a device,
// and the owner then changes the passwords anyway. The check keeps out what a person would guess in
// the first minutes (a word, a name and a year, a run of keys), not what a machine could take years
// over.
const minimumBits = 35.0

// commonPassphrases are the passwords everyone tries first, each worth a few bits.
var commonPassphrases = map[string]bool{
	"password": true, "passw0rd": true, "letmein": true, "welcome": true, "iloveyou": true,
	"qwerty": true, "qwertyuiop": true, "admin": true, "monkey": true, "dragon": true,
	"football": true, "baseball": true, "sunshine": true, "princess": true, "master": true,
	"shadow": true, "superman": true, "trustno1": true, "hunter": true, "changeme": true,
	"secret": true, "outwright": true, "outlook": true, "summer": true, "winter": true,
	"login": true, "whatever": true, "freedom": true, "computer": true, "starwars": true,
}

// runs are the orders a keyboard and the alphabet put characters in: a character that follows its
// neighbour in one of them, in either direction, adds nothing a guesser would not try.
var runs = []string{"abcdefghijklmnopqrstuvwxyz", "0123456789", "qwertyuiop", "asdfghjkl", "zxcvbnm"}

// CheckStrength is nil for a passphrase worth at least the minimum, and ErrWeakPassphrase for one
// that is not. The words the app made are always strong enough; six words the owner typed are
// judged like any other text, so the same word six times is not.
func (p Passphrase) CheckStrength() error {
	if p.made {
		return nil
	}
	if estimatedBits(p.text) < minimumBits {
		return ErrWeakPassphrase
	}
	return nil
}

// estimatedBits is roughly how many bits of guessing a passphrase costs: a dictionary word costs
// what picking it from the list does, a repeat or a run of keys almost nothing, every other
// character what picking it from its kind (digit, letter, other) does.
func estimatedBits(text string) float64 {
	words, err := wordSet()
	if err != nil {
		return 0
	}
	runes := []rune(strings.ToLower(text))
	seen := map[string]bool{}
	bits := 0.0
	// start is where the characters after the last dictionary word begin: a run is only of those.
	start := 0
	for i := 0; i < len(runes); {
		if n, word := dictionaryWordAt(runes[i:], words); n > 0 {
			switch {
			case seen[word]:
				bits++
			case commonPassphrases[word]:
				bits += 8
			default:
				bits += math.Log2(float64(len(words)))
			}
			seen[word] = true
			i += n
			start = i
			continue
		}
		repeats := i > start && runes[i-1] == runes[i]
		inRun := i >= start+2 && follows(runes[i-2], runes[i-1]) && follows(runes[i-1], runes[i])
		if !repeats && !inRun {
			bits += characterBits(runes[i])
		}
		i++
	}
	return bits
}

// dictionaryWordAt is how many characters of the start of s are a word of the list or a common
// password (at least four), the longest such, and the word.
func dictionaryWordAt(s []rune, words map[string]bool) (int, string) {
	for n := min(len(s), 12); n >= 4; n-- {
		if w := string(s[:n]); words[w] || commonPassphrases[w] {
			return n, w
		}
	}
	return 0, ""
}

// follows is true when b repeats a or comes next to it in one of the runs; a character counts as
// part of a run when it and the one before it follow their own predecessors.
func follows(a, b rune) bool {
	if a == b {
		return true
	}
	pair := string([]rune{a, b})
	reversed := string([]rune{b, a})
	for _, r := range runs {
		if strings.Contains(r, pair) || strings.Contains(r, reversed) {
			return true
		}
	}
	return false
}

func characterBits(r rune) float64 {
	switch {
	case unicode.IsDigit(r):
		return math.Log2(10)
	case unicode.IsLetter(r) && r < unicode.MaxASCII:
		return math.Log2(26)
	case unicode.IsLetter(r):
		return 6
	case unicode.IsSpace(r) || r == '-':
		return 2
	}
	return 5
}
