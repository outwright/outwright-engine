// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package sieve edits Outwright's blocked senders in a Sieve script (RFC 5228, special-use by
// RFC 8579). The block is two regions between marker comments: the require it needs, first in the
// script, and the rule, right after the owner's own leading requires, so it runs before any of the
// owner's rules. Everything outside the regions is kept byte for byte; the script is never parsed
// beyond its leading requires.
package sieve

import (
	"strings"
)

const (
	beginMarker = "# Outwright blocked senders: begin (managed by Outwright, do not edit)"
	endMarker   = "# Outwright blocked senders: end"
	ruleStart   = `if address :is :all "from" [`
	// maxStripPasses bounds taking regions out of a hostile script whose removal keeps forming new
	// marker pairs.
	maxStripPasses = 64
)

// Target is where a blocked sender's mail goes: the Junk folder's name, and whether the server
// lists special-use, so the rule names the folder by \Junk too.
type Target struct {
	Junk       string
	SpecialUse bool
}

// Requires is the extensions the block needs: fileinto, and special-use when it is used.
func Requires(t Target) []string {
	if t.SpecialUse {
		return []string{"fileinto", "special-use"}
	}
	return []string{"fileinto"}
}

// Blocked is the addresses in the script's Outwright rule, in its order; none when there is no
// block.
func Blocked(script string) []string {
	var out []string
	for _, r := range regions(script) {
		body := script[r[0]:r[1]]
		i := strings.Index(body, ruleStart)
		if i < 0 {
			continue
		}
		out = append(out, stringList(body[i+len(ruleStart):])...)
	}
	return out
}

// Apply is script with Outwright's block set to addrs: the regions taken out, then written again
// around the owner's leading requires. Empty addrs leaves the owner's script alone.
func Apply(script string, addrs []string, t Target) string {
	owner := strip(script)
	if len(addrs) == 0 {
		return owner
	}
	require := "require [" + quotedList(Requires(t), ",") + "];"
	fileinto := "fileinto "
	if t.SpecialUse {
		fileinto += `:specialuse "\\Junk" `
	}
	rule := ruleStart + quotedList(addrs, ", ") + "] { " + fileinto + quote(t.Junk) + "; stop; }"
	at := afterRequires(owner)
	if at == 0 {
		return region(require+"\n"+rule) + owner
	}
	head := owner[:at]
	if !strings.HasSuffix(head, "\n") {
		// A region starts its own line, or it is not one (regions).
		head += "\n"
	}
	return region(require) + head + region(rule) + owner[at:]
}

func region(body string) string { return blockMarks.wrap(body) }

// marks are one kind of Outwright region's begin and end markers.
type marks struct{ begin, end string }

var blockMarks = marks{beginMarker, endMarker}

// wrap is body as a region of this kind, ending its last line.
func (m marks) wrap(body string) string { return m.begin + "\n" + body + "\n" + m.end + "\n" }

// regions are the Outwright regions in script, as [start, end) offsets: each end marker alone on
// its line closes the region of the last begin marker before it, at the start of its line, after
// the region before. A marker inside a line (an owner's comment quoting it) is the owner's.
func regions(script string) [][2]int { return blockMarks.regions(script) }

// regions is regions for this kind of region.
func (m marks) regions(script string) [][2]int {
	var out [][2]int
	from := 0
	for search := 0; search < len(script); {
		i := strings.Index(script[search:], m.end)
		if i < 0 {
			break
		}
		at := search + i
		search = at + len(m.end)
		if at > 0 && script[at-1] != '\n' {
			continue
		}
		end, ok := lineEnd(script, search)
		if !ok {
			continue
		}
		begin := lastAtLineStart(script, from, at, m.begin)
		if begin < 0 {
			continue
		}
		out = append(out, [2]int{begin, end})
		from, search = end, end
	}
	return out
}

// lastAtLineStart is the offset of the last marker in script[from:to] that starts a line, -1 for
// none.
func lastAtLineStart(script string, from, to int, marker string) int {
	for to > from {
		i := strings.LastIndex(script[from:to], marker)
		if i < 0 {
			return -1
		}
		at := from + i
		if at == 0 || script[at-1] == '\n' {
			return at
		}
		to = at
	}
	return -1
}

// lineEnd is the offset after the line end at i (CR LF, LF, or the script's end), or false when
// more text follows on the line.
func lineEnd(s string, i int) (int, bool) {
	switch {
	case i == len(s):
		return i, true
	case strings.HasPrefix(s[i:], "\n"):
		return i + 1, true
	case strings.HasPrefix(s[i:], "\r\n"):
		return i + 2, true
	}
	return 0, false
}

// strip is script with every Outwright region taken out.
func strip(script string) string { return blockMarks.strip(script) }

// strip is script with every region of this kind taken out.
func (m marks) strip(script string) string {
	for range maxStripPasses {
		rs := m.regions(script)
		if len(rs) == 0 {
			break
		}
		var b strings.Builder
		b.Grow(len(script))
		last := 0
		for _, r := range rs {
			b.WriteString(script[last:r[0]])
			last = r[1]
		}
		b.WriteString(script[last:])
		script = b.String()
	}
	return script
}

// afterRequires is where the rule goes: after the script's leading require commands (and the
// rest of the last one's line when that holds nothing more), or 0 when it has none.
func afterRequires(s string) int {
	at, pos := 0, 0
	for {
		p, ok := skipBlank(s, pos)
		if !ok || !hasWordFold(s, p, "require") {
			break
		}
		end, ok := toSemicolon(s, p+len("require"))
		if !ok {
			break
		}
		at, pos = end, end
	}
	if at == 0 {
		return 0
	}
	i := at
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
		i++
	}
	if i < len(s) && s[i] == '\n' {
		at = i + 1
	}
	return pastRegions(s, at)
}

// pastRegions is at, or the end of the Outwright region of either kind it falls inside: a rule
// goes after the last leading require, which may be the one in another region of Outwright's.
func pastRegions(s string, at int) int {
	for _, m := range []marks{blockMarks, replyMarks} {
		for _, r := range m.regions(s) {
			if r[0] < at && at < r[1] {
				at = r[1]
			}
		}
	}
	return at
}

// skipBlank skips whitespace and comments; false for a comment never closed.
func skipBlank(s string, i int) (int, bool) {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n':
			i++
		case s[i] == '#':
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				return len(s), true
			}
			i += j + 1
		case strings.HasPrefix(s[i:], "/*"):
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return 0, false
			}
			i += 2 + j + 2
		default:
			return i, true
		}
	}
	return i, true
}

// hasWordFold is whether s holds word at i, in any case, not followed by an identifier character.
func hasWordFold(s string, i int, word string) bool {
	if i < 0 || len(s)-i < len(word) || !strings.EqualFold(s[i:i+len(word)], word) {
		return false
	}
	j := i + len(word)
	return j == len(s) || !isIdent(s[j])
}

func isIdent(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// toSemicolon is the offset after the ';' that ends a require's arguments, skipping strings and
// comments; false when the command does not end, or is no require.
func toSemicolon(s string, i int) (int, bool) {
	for i < len(s) {
		var ok bool
		if i, ok = skipBlank(s, i); !ok || i >= len(s) {
			return 0, false
		}
		switch c := s[i]; {
		case c == ';':
			return i + 1, true
		case c == '{' || c == '}':
			return 0, false
		case c == '"':
			if i, ok = skipQuoted(s, i+1); !ok {
				return 0, false
			}
		case hasWordFold(s, i, "text") && i+4 < len(s) && s[i+4] == ':':
			if i, ok = skipText(s, i+5); !ok {
				return 0, false
			}
		default:
			i++
		}
	}
	return 0, false
}

// skipQuoted is the offset after a quoted string's closing quote, i just after its opening one.
func skipQuoted(s string, i int) (int, bool) {
	for i < len(s) {
		switch s[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, true
		default:
			i++
		}
	}
	return 0, false
}

// skipText is the offset after a multi-line string (RFC 5228 › 2.4.2), i just after "text:":
// the rest of that line, then lines up to one that is only a dot.
func skipText(s string, i int) (int, bool) {
	nl := strings.IndexByte(s[i:], '\n')
	if nl < 0 {
		return 0, false
	}
	i += nl + 1
	for i < len(s) {
		line, next := s[i:], len(s)
		if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
			line, next = s[i:i+nl], i+nl+1
		}
		if strings.TrimSuffix(line, "\r") == "." {
			return next, true
		}
		i = next
	}
	return 0, false
}

// stringList reads quoted strings separated by commas up to the closing ']'.
func stringList(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		switch s[i] {
		case ' ', ',':
			i++
		case '"':
			var b strings.Builder
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return out
			}
			out = append(out, b.String())
			i++
		default:
			return out
		}
	}
	return out
}

func quotedList(items []string, sep string) string {
	q := make([]string, 0, len(items))
	for _, s := range items {
		q = append(q, quote(s))
	}
	return strings.Join(q, sep)
}

// quote is s as a Sieve quoted string: control characters taken out (no line of the block is
// ever broken), quotes and backslashes escaped.
func quote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r == '"' || r == '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}
