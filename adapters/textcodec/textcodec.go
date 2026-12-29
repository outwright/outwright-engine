// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package textcodec holds the small text decoders MIME and vCard share: hex digits, ISO-8859-1
// and quoted-printable. The input is hostile; nothing is indexed unchecked.
package textcodec

// HexDigit is the value of one hexadecimal digit, either case.
func HexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

// Latin1 reads bytes as ISO-8859-1.
func Latin1(b []byte) string {
	runes := make([]rune, len(b))
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes)
}

// QuotedPrintable reads quoted-printable, leniently: a soft break (= at a line's end) is dropped,
// an = that starts no escape stays as it is, and in a header (RFC 2047's Q) _ is a space.
func QuotedPrintable(in []byte, header bool) []byte {
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); {
		c := in[i]
		if c != '=' {
			if header && c == '_' {
				c = ' '
			}
			out = append(out, c)
			i++
			continue
		}
		if i+2 < len(in) {
			if hi, ok := HexDigit(in[i+1]); ok {
				if lo, ok := HexDigit(in[i+2]); ok {
					out = append(out, hi<<4|lo)
					i += 3
					continue
				}
			}
		}
		switch {
		case i+1 < len(in) && in[i+1] == '\n':
			i += 2
		case i+2 < len(in) && in[i+1] == '\r' && in[i+2] == '\n':
			i += 3
		default:
			out = append(out, c)
			i++
		}
	}
	return out
}
