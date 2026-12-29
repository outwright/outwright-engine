// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"encoding/base64"
	stdmime "mime"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxWord is the longest word or id written as it is; a longer one cannot be folded within RFC
	// 5322's longest line (998 octets without its CRLF).
	maxWord = 900
	// foldAt is where folding aims to end a line (RFC 5322's recommended 78).
	foldAt = 78
	// maxAddress is the longest address SMTP takes (RFC 5321's path, less its brackets).
	maxAddress = 254
	// addressRoom is the room a display name leaves on its line for " <address>" at its longest.
	addressRoom = maxAddress + 3
)

// cleanHeader removes CR, LF and NUL, which could end a header or smuggle another; other control
// characters become spaces.
func cleanHeader(v string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == 0:
			return -1
		case (r < 0x20 && r != '\t') || r == 0x7f:
			return ' '
		}
		return r
	}, v)
}

// longestSpaceRun is the longest run of spaces in s, which folding cannot break.
func longestSpaceRun(s string) int {
	longest, run := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// isPlain is ASCII that reads as written: no encoded-word opener, and no word or run of spaces
// too long to fold.
func isPlain(text string) bool {
	if !isASCII(text) || strings.Contains(text, "=?") || longestSpaceRun(text) > maxWord {
		return false
	}
	for _, w := range strings.Split(text, " ") {
		if len(w) > maxWord {
			return false
		}
	}
	return true
}

// unstructured is header text: plain ASCII folded at its spaces, or encoded words a line each.
// used is how much of the first line the header's name takes.
func unstructured(v string, used int) string {
	text := cleanHeader(v)
	if isPlain(text) {
		return foldAtSpaces(text, used)
	}
	return strings.Join(encodeWords(text), "\r\n ")
}

// foldAtSpaces breaks before a run of spaces wherever a line would pass foldAt, never where only
// spaces would follow, so no line is white space alone; unfolding gives text back.
func foldAtSpaces(text string, used int) string {
	var out strings.Builder
	line := used
	var seg strings.Builder
	segHasWord := false
	flush := func() {
		if seg.Len() == 0 {
			return
		}
		s := seg.String()
		if out.Len() > 0 && segHasWord && strings.HasPrefix(s, " ") && line+len(s) > foldAt {
			out.WriteString("\r\n")
			line = 0
		}
		out.WriteString(s)
		line += len(s)
		seg.Reset()
		segHasWord = false
	}
	for _, r := range text {
		if r == ' ' && segHasWord {
			flush()
		}
		if r != ' ' {
			segHasWord = true
		}
		seg.WriteRune(r)
	}
	flush()
	return out.String()
}

func trimHorizontal(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
}

func plainNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) || strings.ContainsRune(" !#$%&'*+-/=?^_`{|}~", r)
}

// displayName is a display name as written: as it is, quoted, or as encoded words.
func displayName(name string) string {
	text := trimHorizontal(cleanHeader(name))
	written := text
	if strings.IndexFunc(text, func(r rune) bool { return !plainNameRune(r) }) >= 0 {
		written = "\"" + strings.ReplaceAll(strings.ReplaceAll(text, "\\", "\\\\"), "\"", "\\\"") + "\""
	}
	longest := 0
	for _, run := range strings.Split(written, " ") {
		longest = max(longest, len(run))
	}
	if !isASCII(text) || strings.Contains(text, "=?") || max(longest, longestSpaceRun(written)) > maxWord-addressRoom {
		return strings.Join(encodeWords(text), "\r\n ")
	}
	return foldAtSpaces(written, 6)
}

// writtenAddress is an address as written in a header and a path: an addr-spec without white
// space, brackets or commas outside its quoted local part, its domain in A-labels (as it is when
// it has none; sending refuses it).
func writtenAddress(email string) string {
	kept := AddrSpec(cleanHeader(email), "<>,")
	if a, ok := ASCIIAddress(kept); ok {
		return a
	}
	return kept
}

// mailbox is "Name <address>", "" for an address that is blank or longer than SMTP takes.
func mailbox(a Address) string {
	email := writtenAddress(a.Email)
	if email == "" || len(email) > maxAddress {
		return ""
	}
	if trimHorizontal(cleanHeader(a.Name)) == "" {
		return email
	}
	written := displayName(a.Name)
	last := written
	if i := strings.LastIndex(written, "\r\n"); i >= 0 {
		last = written[i+2:]
	}
	gap := " "
	if len(last)+len(email)+3 > foldAt {
		gap = "\r\n "
	}
	return written + gap + "<" + email + ">"
}

// addressHeader is "Name: item, item" folded at the commas; "" when no address can be written.
func addressHeader(name string, list []Address) string {
	var items []string
	for _, a := range list {
		if m := mailbox(a); m != "" {
			items = append(items, m)
		}
	}
	if len(items) == 0 {
		return ""
	}
	return fold(name, items, ",")
}

// fold is items after "Name: ", a new line before any that would pass 78 columns. An item folded
// already leaves the line at its own last line.
func fold(name string, items []string, sep string) string {
	var out strings.Builder
	out.WriteString(name + ": ")
	lineLen := out.Len()
	for i, item := range items {
		lines := strings.Split(item, "\r\n")
		if i > 0 {
			if lineLen+len(lines[0])+len(sep)+1 > foldAt-2 {
				out.WriteString(sep + "\r\n ")
				lineLen = 1
			} else {
				out.WriteString(sep + " ")
				lineLen += len(sep) + 1
			}
		}
		out.WriteString(item)
		if len(lines) > 1 {
			lineLen = len(lines[len(lines)-1])
		} else {
			lineLen += len(item)
		}
	}
	return out.String()
}

// writtenMessageID is "<id>"; false for an id that is empty, too long for a line of its own, or
// with a byte outside printable ASCII (RFC 5322 section 3.6.4), which would ask SMTPUTF8 of the
// server for a header no one reads.
func writtenMessageID(v string) (string, bool) {
	id := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '<' || r == '>' {
			return -1
		}
		return r
	}, cleanHeader(v))
	if id == "" || len(id) > maxWord {
		return "", false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return "", false
		}
	}
	return "<" + id + ">", true
}

// mediaToken is v's media type alone, without its parameters ("text/plain; charset=utf-8" is
// text/plain), cleaned to a token; fallback when there is none.
func mediaToken(v, fallback string) string {
	v = cleanHeader(v)
	if media, _, err := stdmime.ParseMediaType(v); err == nil {
		v = media
	} else {
		v, _, _ = strings.Cut(v, ";")
	}
	t := strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf || unicode.IsSpace(r) || r == ';' || r == '"' || r == '(' || r == ')' {
			return -1
		}
		return r
	}, v)
	// A media type is at most 127 characters, a slash and 127 more (RFC 6838 section 4.2).
	if strings.Contains(t, "/") && len(t) <= 255 {
		return t
	}
	return fallback
}

const percentSafe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!#$&+-.^_`|~"

// filenameParameters is filename="..." for an ASCII name; otherwise an ASCII fallback beside
// RFC 2231's filename*, in continuations short enough for a line each.
func filenameParameters(filename string) string {
	rs := []rune(cleanHeader(filename))
	name := string(rs[:min(len(rs), 120)])
	fallback := strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	if isASCII(name) {
		return "filename=\"" + fallback + "\""
	}
	pieces := []string{}
	piece := "UTF-8''"
	for _, c := range []byte(name) {
		unit := string(rune(c))
		if !strings.ContainsRune(percentSafe, rune(c)) || c >= utf8.RuneSelf {
			unit = "%" + string("0123456789ABCDEF"[c>>4]) + string("0123456789ABCDEF"[c&15])
		}
		if len(piece)+len(unit) > 60 {
			pieces = append(pieces, piece)
			piece = ""
		}
		piece += unit
	}
	pieces = append(pieces, piece)
	parts := []string{"filename=\"" + fallback + "\""}
	for i, p := range pieces {
		parts = append(parts, "filename*"+itoa(i)+"*="+p)
	}
	return strings.Join(parts, ";\r\n ")
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// encodeQuotedPrintable is quoted-printable with CRLF hard breaks and lines of at most 76
// characters. An F that starts a line "From " is encoded (RFC 3156 section 3), so a mail store
// that marks such lines cannot break a signature.
func encodeQuotedPrintable(text string) []byte {
	in := []byte(text)
	out := make([]byte, 0, len(in)+len(in)/8)
	const hex = "0123456789ABCDEF"
	lineLen := 0
	for i := 0; i < len(in); {
		c := in[i]
		i++
		hasNext := i < len(in)
		var next byte
		if hasNext {
			next = in[i]
		}
		if c == '\r' && hasNext && next == '\n' {
			continue
		}
		if c == '\r' || c == '\n' {
			out = append(out, '\r', '\n')
			lineLen = 0
			continue
		}
		atLineEnd := !hasNext || next == '\r' || next == '\n'
		printable := c >= 0x21 && c <= 0x7e && c != '='
		literal := printable || ((c == ' ' || c == '\t') && !atLineEnd)
		piece := []byte{c}
		if !literal {
			piece = []byte{'=', hex[c>>4], hex[c&15]}
		}
		if lineLen+len(piece) > 75 {
			out = append(out, '=', '\r', '\n')
			lineLen = 0
		}
		// Decided after the soft break, which may have put this F at a line's start.
		if c == 'F' && lineLen == 0 && bytes.HasPrefix(in[i:], []byte("rom ")) {
			piece = []byte{'=', hex[c>>4], hex[c&15]}
		}
		out = append(out, piece...)
		lineLen += len(piece)
	}
	return out
}

// base64Lines is base64 in lines of 76 characters, separated by CRLF.
func base64Lines(b []byte) []byte {
	enc := base64.StdEncoding.EncodeToString(b)
	out := make([]byte, 0, len(enc)+len(enc)/38+2)
	for start := 0; start < len(enc); start += 76 {
		if start > 0 {
			out = append(out, '\r', '\n')
		}
		out = append(out, enc[start:min(start+76, len(enc))]...)
	}
	return out
}
