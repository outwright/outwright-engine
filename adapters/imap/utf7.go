// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"strings"
	"unicode/utf16"
)

const utf7Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,"

func utf7Sextet(b byte) (uint32, bool) {
	switch {
	case b >= 'A' && b <= 'Z':
		return uint32(b - 'A'), true
	case b >= 'a' && b <= 'z':
		return uint32(b-'a') + 26, true
	case b >= '0' && b <= '9':
		return uint32(b-'0') + 52, true
	case b == '+':
		return 62, true
	case b == ',':
		return 63, true
	}
	return 0, false
}

// DecodeUTF7 reads a mailbox name in modified UTF-7 (RFC 3501 section 5.1.3): printable ASCII
// stands for itself, &- is &, and anything else is UTF-16BE in base64 with , for /, between & and
// -. False when it is not modified UTF-7.
func DecodeUTF7(s string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x80 {
			return "", false
		}
		if b != '&' {
			out.WriteByte(b)
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '-')
		if end < 0 {
			return "", false
		}
		end += i + 1
		if end == i+1 {
			out.WriteByte('&')
		} else {
			text, ok := decodeUTF7Run(s[i+1 : end])
			if !ok {
				return "", false
			}
			out.WriteString(text)
		}
		i = end + 1
	}
	return out.String(), true
}

func decodeUTF7Run(run string) (string, bool) {
	var units []uint16
	var bits uint32
	count := 0
	for i := 0; i < len(run); i++ {
		v, ok := utf7Sextet(run[i])
		if !ok {
			return "", false
		}
		bits = bits<<6 | v
		count += 6
		if count >= 16 {
			count -= 16
			units = append(units, uint16(bits>>uint(count)))
			bits &= 1<<uint(count) - 1
		}
	}
	if count >= 6 || bits != 0 || len(units) == 0 {
		return "", false
	}
	// Valid UTF-16 only: a lone surrogate is no name.
	for i := 0; i < len(units); i++ {
		switch {
		case units[i] >= 0xD800 && units[i] < 0xDC00:
			if i+1 >= len(units) || units[i+1] < 0xDC00 || units[i+1] >= 0xE000 {
				return "", false
			}
			i++
		case units[i] >= 0xDC00 && units[i] < 0xE000:
			return "", false
		}
	}
	return string(utf16.Decode(units)), true
}

// EncodeUTF7 writes a mailbox name in modified UTF-7.
func EncodeUTF7(name string) string {
	var out strings.Builder
	var pending []uint16
	flush := func() {
		if len(pending) == 0 {
			return
		}
		var bits uint32
		count := 0
		out.WriteByte('&')
		for _, u := range pending {
			bits = bits<<16 | uint32(u)
			count += 16
			for count >= 6 {
				count -= 6
				out.WriteByte(utf7Alphabet[(bits>>uint(count))&0x3f])
			}
			bits &= 1<<uint(count) - 1
		}
		if count > 0 {
			out.WriteByte(utf7Alphabet[(bits<<uint(6-count))&0x3f])
		}
		out.WriteByte('-')
		pending = pending[:0]
	}
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e {
			flush()
			if r == '&' {
				out.WriteString("&-")
			} else {
				out.WriteRune(r)
			}
			continue
		}
		pending = append(pending, utf16.Encode([]rune{r})...)
	}
	flush()
	return out.String()
}
