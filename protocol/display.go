// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"strings"
	"unicode"
)

// UnsafeToShow is whether r, in text someone else wrote, must not reach a person's screen as it
// is: a control character, a line or paragraph separator, or a direction mark or override, any of
// which could forge a line or turn the text around. The gate's alert, the CLI and every client
// showing a report remove these (protocol.md, the ask's report).
func UnsafeToShow(r rune) bool {
	return unicode.IsControl(r) || r == 0x2028 || r == 0x2029 || r == 0x200e || r == 0x200f ||
		r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// OneLine is someone else's text as one line: what is unsafe to show (line breaks and tabs among
// it) as spaces, invalid UTF-8 replaced.
func OneLine(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if UnsafeToShow(r) {
			return ' '
		}
		return r
	}, s))
}
