// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// maxLabel is the longest DNS label (RFC 1035 section 2.3.4).
const maxLabel = 63

// ASCIIAddress is an address as it goes on the wire: its domain in A-labels (IDNA, RFC 5890, by
// Punycode, RFC 3492), which every server takes; its local part as it is, which needs SMTPUTF8
// (RFC 6531) when it is not ASCII. False when the domain has no ASCII form; text without an @ is
// given back as it is.
func ASCIIAddress(email string) (string, bool) {
	at := domainAt(email)
	if at < 0 {
		return email, true
	}
	d, ok := ASCIIDomain(email[at+1:])
	if !ok {
		return "", false
	}
	return email[:at] + "@" + d, true
}

// ASCIIDomain is each non-ASCII label lowercased, composed (NFC) and written as xn-- and its
// Punycode; ASCII labels stay as they are. False when a label comes out longer than DNS takes.
func ASCIIDomain(domain string) (string, bool) {
	labels := strings.Split(domain, ".")
	for i, label := range labels {
		if isASCII(label) {
			continue
		}
		enc, ok := punycode([]rune(norm.NFC.String(strings.ToLower(strings.ToValidUTF8(label, "�")))))
		if !ok || len("xn--"+enc) > maxLabel {
			return "", false
		}
		labels[i] = "xn--" + enc
	}
	return strings.Join(labels, "."), true
}

// AddrSpec is an addr-spec (RFC 5322 section 3.4.1) as kept and sent: CR, LF and NUL gone
// everywhere; outside quoted strings also white space (the folding between tokens) and the
// characters of alsoDrop; inside them every other character kept, escapes as escapes. An unclosed
// quoted string is closed, and a local part quoted though it needs no quotes is unquoted, being
// the same mailbox.
func AddrSpec(s, alsoDrop string) string {
	var out strings.Builder
	inQuote, escaped := false, false
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == 0:
		case escaped:
			escaped = false
			writeCounted("addrspec", &out, r)
		case inQuote:
			writeCounted("addrspec", &out, r)
			switch r {
			case '\\':
				escaped = true
			case '"':
				inQuote = false
			}
		case unicode.IsSpace(r) || strings.ContainsRune(alsoDrop, r):
		default:
			writeCounted("addrspec", &out, r)
			inQuote = r == '"'
		}
	}
	spec := out.String()
	if escaped {
		spec = spec[:len(spec)-1]
	}
	if inQuote || escaped {
		spec += "\""
	}
	return unquotedLocalPart(spec)
}

// unquotedLocalPart is the address with a local part of one quoted string written as a dot-atom
// when its text is one.
func unquotedLocalPart(spec string) string {
	at := domainAt(spec)
	if at < 2 || spec[0] != '"' || spec[at-1] != '"' {
		return spec
	}
	var text strings.Builder
	escaped := false
	for _, r := range spec[1 : at-1] {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
			continue
		case r == '"':
			return spec // more than one quoted string
		}
		writeCounted("addrspec", &text, r)
	}
	if !isDotAtom(text.String()) {
		return spec
	}
	return text.String() + spec[at:]
}

// isDotAtom is whether s is atext runs joined by single dots (RFC 5322 section 3.2.3, with
// RFC 6532's UTF-8).
func isDotAtom(s string) bool {
	for _, part := range strings.Split(s, ".") {
		if part == "" || strings.IndexFunc(part, func(r rune) bool { return !isAtext(r) }) >= 0 {
			return false
		}
	}
	return true
}

func isAtext(r rune) bool {
	if r >= utf8.RuneSelf {
		return !unicode.IsSpace(r) && !unicode.IsControl(r)
	}
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", r)
}

// domainAt is the index of the @ before the domain: the last one outside quoted strings, -1 for
// none.
func domainAt(email string) int {
	at, inQuote, escaped := -1, false, false
	for i := 0; i < len(email); i++ {
		switch c := email[i]; {
		case escaped:
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case c == '@' && !inQuote:
			at = i
		}
	}
	return at
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Punycode, RFC 3492 section 6.3.
const (
	pcBase, pcTMin, pcTMax, pcSkew, pcDamp = 36, 1, 26, 38, 700
	pcInitialBias, pcInitialN              = 72, 128
)

// punycode encodes at most maxLabel code points (false for more), so every sum stays far inside
// int: the largest delta is about 0x10FFFF times 64.
func punycode(in []rune) (string, bool) {
	if len(in) > maxLabel {
		return "", false
	}
	var out strings.Builder
	for _, r := range in {
		if r < 0x80 {
			out.WriteRune(r)
		}
	}
	basic := out.Len()
	handled := basic
	if basic > 0 {
		out.WriteByte('-')
	}
	n, delta, bias := pcInitialN, 0, pcInitialBias
	for handled < len(in) {
		next := -1
		for _, r := range in {
			if int(r) >= n && (next < 0 || int(r) < next) {
				next = int(r)
			}
		}
		if next < 0 {
			return "", false
		}
		delta += (next - n) * (handled + 1)
		n = next
		for _, r := range in {
			if int(r) < n {
				delta++
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := pcBase; k <= pcBase*16; k += pcBase {
				t := k - bias
				if k <= bias {
					t = pcTMin
				} else if k >= bias+pcTMax {
					t = pcTMax
				}
				if q < t {
					break
				}
				out.WriteByte(pcDigit(t + (q-t)%(pcBase-t)))
				q = (q - t) / (pcBase - t)
			}
			out.WriteByte(pcDigit(q))
			bias = pcAdapt(delta, handled+1, handled == basic)
			delta = 0
			handled++
		}
		delta++
		n++
	}
	return out.String(), true
}

func pcAdapt(delta, points int, first bool) int {
	if first {
		delta /= pcDamp
	} else {
		delta /= 2
	}
	delta += delta / points
	k := 0
	for delta > ((pcBase-pcTMin)*pcTMax)/2 {
		delta /= pcBase - pcTMin
		k += pcBase
	}
	return k + (pcBase-pcTMin+1)*delta/(delta+pcSkew)
}

func pcDigit(v int) byte {
	if v < 26 {
		return byte('a' + v)
	}
	return byte('0' + min(max(v-26, 0), 9))
}
