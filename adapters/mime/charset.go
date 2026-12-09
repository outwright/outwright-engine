// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
)

// DecodeCharset is bytes in the charset label names, as text. It never fails: an unknown label,
// or bytes that do not fit the charset, fall back to UTF-8 when the bytes are valid UTF-8 and to
// Latin-1 otherwise. A UTF-8 label keeps what it can and marks the rest.
func DecodeCharset(b []byte, label string) string {
	clean := strings.ToLower(strings.Trim(label, " \t\"'"))
	if clean == "utf-8" || clean == "utf8" || clean == "us-ascii" || clean == "ascii" {
		return strings.ToValidUTF8(string(b), "�")
	}
	if enc := charsetFor(clean); enc != nil {
		if out, err := enc.NewDecoder().Bytes(b); err == nil && utf8.Valid(out) && !strings.ContainsRune(string(out), utf8.RuneError) {
			return string(out)
		}
	}
	if utf8.Valid(b) {
		return string(b)
	}
	return latin1(b)
}

// charsetFor is the encoding an IANA name or a common alias names; nil when none.
func charsetFor(label string) encoding.Encoding {
	if label == "" || len(label) > 64 {
		return nil
	}
	if enc, err := ianaindex.IANA.Encoding(label); err == nil && enc != nil {
		return enc
	}
	if enc, err := htmlindex.Get(label); err == nil && enc != nil {
		return enc
	}
	return nil
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}
