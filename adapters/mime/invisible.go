// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// padding is whether r is one of the characters senders repeat as padding after a mail's
// preheader: they show as nothing and are no white space. The format characters that text
// needs (bidirectional controls, tag characters, the Arabic and other scripts' format
// controls) are not among them.
func padding(r rune) bool {
	switch r {
	case 0x00AD, 0x034F, 0x115F, 0x1160, 0x180E, 0x200B, 0x200C, 0x200D, 0x2060, 0x3164, 0xFEFF, 0xFFA0:
		return true
	}
	return false
}

// WithoutPadding is text without its invisible padding. White space is left as it is, and so is
// every padding character that is part of a word: a word made only of padding characters is
// dropped, and so are the padding characters before a word's first visible character, a run of
// two or more of them inside a word, and those after its last visible one, except a zero width
// joiner or non-joiner right after it (a Malayalam chillu, an emoji sequence). A lone one inside
// a word (a joiner, a word break in Thai or Khmer, a soft hyphen) stays.
// Bytes that are no UTF-8 go with the padding: left in, two of them could meet where padding was
// taken out and make a new padding character.
func WithoutPadding(text string) string {
	if !strings.ContainsFunc(text, padding) {
		return text
	}
	text = strings.ToValidUTF8(text, "")
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		if unicode.IsSpace(r) {
			b.WriteString(text[i : i+n])
			i += n
			continue
		}
		j := i
		for j < len(text) {
			next, m := utf8.DecodeRuneInString(text[j:])
			if unicode.IsSpace(next) {
				break
			}
			j += m
		}
		writeWord(&b, text[i:j])
		i = j
	}
	return b.String()
}

// writeWord writes word (no white space in it) without its padding, as WithoutPadding says.
func writeWord(b *strings.Builder, word string) {
	seen := false
	for i := 0; i < len(word); {
		r, n := utf8.DecodeRuneInString(word[i:])
		if !padding(r) {
			b.WriteString(word[i : i+n])
			seen = true
			i += n
			continue
		}
		j := i + n
		for j < len(word) {
			next, m := utf8.DecodeRuneInString(word[j:])
			if !padding(next) {
				break
			}
			j += m
		}
		switch {
		case !seen:
		case j == len(word):
			if r == 0x200C || r == 0x200D {
				b.WriteString(word[i : i+n])
			}
		case j == i+n:
			b.WriteString(word[i:j])
		}
		i = j
	}
}

// PreviewOfServerText is a preview made from the plain text a mail server gives as its own
// preview of a message (Microsoft's bodyPreview): its invisible padding is dropped and the rest
// is made one line of at most maxChars characters. Its text is otherwise the sender's, as it is.
func PreviewOfServerText(text string, maxChars int) string {
	limit := max(0, min(maxChars, 10_000))
	if limit == 0 {
		return ""
	}
	return squeezed(prefixRunes(text, 1<<16), limit)
}
