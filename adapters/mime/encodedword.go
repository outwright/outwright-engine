// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"encoding/base64"
	"slices"
	"strings"
	"unicode"
)

// decodeTransfer undoes a Content-Transfer-Encoding, leniently.
func decodeTransfer(b []byte, enc string) []byte {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return lenientBase64(b)
	case "quoted-printable":
		return quotedPrintable(b, false)
	}
	return b
}

const standardAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// standardDigit maps each byte to the standard alphabet's digit of the same value (the URL-safe
// '-' and '_' to '+' and '/'), and every byte that is no digit of either to 0.
var standardDigit = func() (t [256]byte) {
	for i := range len(standardAlphabet) {
		t[standardAlphabet[i]] = standardAlphabet[i]
	}
	t['-'], t['_'] = '+', '/'
	return t
}()

// base64Chunk is how many digits lenientBase64 gathers before decoding them: a multiple of four,
// so each chunk decodes on its own.
const base64Chunk = 64 << 10

// lenientBase64 reads base64 and its URL-safe form, skipping anything that is not a digit of it
// (padding too): the digits, run together, are read as one stream, and a last one or two left
// over make what bits they hold. A line of whole groups of standard digits (nearly every line of
// an attachment) is decoded as it stands; any other is gathered a digit at a time and decoded a
// chunk at a time, so a large body reads at the speed of the standard decoder.
func lenientBase64(in []byte) []byte {
	out := make([]byte, 0, len(in)/4*3+3)
	var chunk [base64Chunk]byte
	n := 0
	for len(in) > 0 {
		line, rest, _ := bytes.Cut(in, []byte{'\n'})
		in = rest
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if n%4 == 0 && len(line)%4 == 0 {
			out, n = appendDigits(out, chunk[:n]), 0
			if decoded, ok := appendLine(out, line); ok {
				out = decoded
				continue
			}
		}
		for _, c := range line {
			d := standardDigit[c]
			if d == 0 {
				continue
			}
			chunk[n] = d
			n++
			if n == len(chunk) {
				out, n = appendDigits(out, chunk[:n]), 0
			}
		}
	}
	return appendDigits(out, chunk[:n])
}

// appendLine is out with the line decoded, when it is whole groups of standard digits and nothing
// else; false, and out as it was, for any other line.
func appendLine(out, line []byte) ([]byte, bool) {
	at, size := len(out), len(line)/4*3
	grown := slices.Grow(out, size)[:at+size]
	if n, err := base64.RawStdEncoding.Decode(grown[at:], line); err != nil || n != size {
		return out, false
	}
	return grown, true
}

// appendDigits is out with the standard digits decoded: whole groups of four by the standard
// decoder, then the one to three left over a byte for every eight bits they hold, any bits beyond
// dropped.
func appendDigits(out, digits []byte) []byte {
	whole := len(digits) - len(digits)%4
	if decoded, ok := appendLine(out, digits[:whole]); ok {
		out = decoded
	}
	var acc, bits uint32
	for _, d := range digits[whole:] {
		acc = acc<<6 | uint32(strings.IndexByte(standardAlphabet, d))
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits))
			acc &= 1<<bits - 1
		}
	}
	return out
}

func hexDigit(c byte) (byte, bool) {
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

// quotedPrintable reads quoted-printable, leniently; in a header, _ is a space.
func quotedPrintable(in []byte, header bool) []byte {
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
			if hi, ok := hexDigit(in[i+1]); ok {
				if lo, ok := hexDigit(in[i+2]); ok {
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

// decodeWords decodes every RFC 2047 encoded word in an unstructured header value. White space
// between two encoded words is dropped, as the RFC says; a word that does not decode stays text.
// A word glued to other text ("=?utf-8?Q?P=C3=A5minels?=e") is decoded too, as mail readers do,
// though the RFC asks senders for white space around it.
func decodeWords(in string) string {
	if !strings.Contains(in, "=?") {
		return in
	}
	var out strings.Builder
	pending := ""
	lastEncoded := false
	for _, tok := range tokens(in) {
		if tok.space {
			pending += tok.text
			continue
		}
		text, first, last := decodeToken(tok.text)
		if !(lastEncoded && first) {
			out.WriteString(pending)
		}
		out.WriteString(text)
		lastEncoded = last
		pending = ""
	}
	return out.String() + pending
}

// decodeToken decodes the encoded words in a run of text without white space, and says whether
// the run starts and ends with one.
func decodeToken(tok string) (text string, first, last bool) {
	var out strings.Builder
	rest := tok
	for {
		i := strings.Index(rest, "=?")
		if i < 0 {
			out.WriteString(rest)
			return out.String(), first, false
		}
		n := encodedWordLength(rest[i:])
		if n == 0 {
			out.WriteString(rest[:i+2])
			rest = rest[i+2:]
			continue
		}
		w, ok := decodeWord(rest[i : i+n])
		if !ok {
			out.WriteString(rest[:i+2])
			rest = rest[i+2:]
			continue
		}
		if out.Len() == 0 && i == 0 {
			first = true
		}
		out.WriteString(rest[:i])
		out.WriteString(w)
		rest = rest[i+n:]
		if rest == "" {
			return out.String(), first, true
		}
	}
}

// encodedWordLength is the length of the encoded word "=?charset?X?text?=" that s starts with,
// or 0. Neither the charset nor the text holds a "?".
func encodedWordLength(s string) int {
	if !strings.HasPrefix(s, "=?") {
		return 0
	}
	charset := strings.IndexByte(s[2:], '?')
	if charset <= 0 {
		return 0
	}
	enc := 2 + charset + 1
	if enc+1 >= len(s) || s[enc+1] != '?' {
		return 0
	}
	text := enc + 2
	end := strings.IndexByte(s[text:], '?')
	if end < 0 || text+end+1 >= len(s) || s[text+end+1] != '=' {
		return 0
	}
	return text + end + 2
}

type token struct {
	text  string
	space bool
}

func tokens(in string) []token {
	var out []token
	var cur strings.Builder
	curSpace := false
	for _, r := range in {
		sp := unicode.IsSpace(r)
		if cur.Len() > 0 && sp != curSpace {
			out = append(out, token{cur.String(), curSpace})
			cur.Reset()
		}
		curSpace = sp
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, token{cur.String(), curSpace})
	}
	return out
}

func decodeWord(tok string) (string, bool) {
	if !strings.HasPrefix(tok, "=?") || !strings.HasSuffix(tok, "?=") || len([]rune(tok)) < 8 {
		return "", false
	}
	parts := strings.SplitN(tok[2:len(tok)-2], "?", 3)
	if len(parts) != 3 {
		return "", false
	}
	label, _, _ := strings.Cut(parts[0], "*")
	var b []byte
	switch strings.ToLower(parts[1]) {
	case "b":
		b = lenientBase64([]byte(parts[2]))
	case "q":
		b = quotedPrintable([]byte(parts[2]), true)
	default:
		return "", false
	}
	return DecodeCharset(b, label), true
}

// encodeWords is text as B-encoded UTF-8 words of at most 45 bytes each (72 characters encoded).
func encodeWords(in string) []string {
	var words []string
	var chunk []byte
	for _, r := range in {
		enc := []byte(string(r))
		if len(chunk)+len(enc) > 45 {
			words = append(words, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
			chunk = nil
		}
		chunk = append(chunk, enc...)
	}
	if len(chunk) > 0 {
		words = append(words, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
	}
	return words
}
