// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sieve

import "strings"

// maxScript is the most of a script read token by token; a longer one is not read.
const maxScript = 1 << 20

type tokenKind int

const (
	tokIdent tokenKind = iota
	tokTag
	tokString
	tokNumber
	tokPunct
)

// token is one of a script's tokens (RFC 5228 § 8.1): a string's text unescaped (a multi-line
// string's dots unstuffed), a tag without its colon.
type token struct {
	kind tokenKind
	text string
}

// tokenize is script's tokens, comments and white space skipped, up to the first that does not
// end (an unclosed string or comment) or the end; false when script is longer than maxScript.
func tokenize(s string) ([]token, bool) {
	if len(s) > maxScript {
		return nil, false
	}
	var out []token
	for i := 0; i < len(s); {
		var ok bool
		if i, ok = skipBlank(s, i); !ok || i >= len(s) {
			break
		}
		c := s[i]
		switch {
		case c == '"':
			end, ok := skipQuoted(s, i+1)
			if !ok {
				return out, true
			}
			out = append(out, token{tokString, unquote(s[i+1 : end-1])})
			i = end
		case hasWordFold(s, i, "text") && i+4 < len(s) && s[i+4] == ':':
			end, ok := skipText(s, i+5)
			if !ok {
				return out, true
			}
			out = append(out, token{tokString, textBody(s[i+5 : end])})
			i = end
		case c == ':' && i+1 < len(s) && isIdentStart(s[i+1]):
			j := identEnd(s, i+1)
			out = append(out, token{tokTag, s[i+1 : j]})
			i = j
		case isIdentStart(c):
			j := identEnd(s, i)
			out = append(out, token{tokIdent, s[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && (s[j] >= '0' && s[j] <= '9' || strings.IndexByte("KMGkmg", s[j]) >= 0) {
				j++
			}
			out = append(out, token{tokNumber, s[i:j]})
			i = j
		case strings.IndexByte(";{}[],()", c) >= 0:
			out = append(out, token{tokPunct, s[i : i+1]})
			i++
		default:
			i++
		}
	}
	return out, true
}

func isIdentStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func identEnd(s string, i int) int {
	for i < len(s) && isIdent(s[i]) {
		i++
	}
	return i
}

// unquote is a quoted string's content with its escapes read (RFC 5228 § 2.4.2).
func unquote(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// textBody is a multi-line string's text, from just after "text:" to after its closing dot line:
// the lines after the first, the dot line left out, each leading ".." made ".".
func textBody(s string) string {
	nl := strings.IndexByte(s, '\n')
	if nl < 0 {
		return ""
	}
	lines := strings.SplitAfter(s[nl+1:], "\n")
	var b strings.Builder
	for _, line := range lines {
		if strings.TrimRight(line, "\r\n") == "." {
			break
		}
		b.WriteString(strings.TrimPrefix(line, "."))
	}
	return b.String()
}
