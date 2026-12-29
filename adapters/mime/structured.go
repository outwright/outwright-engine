// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// maxParams is the most parameters read from one header.
const maxParams = 128

// StructuredField reads a header such as Content-Type: its value, lowercased, and its parameters
// by lowercase name (RFC 2045, with RFC 2231 continuations and charsets).
func StructuredField(in string) (string, map[string]string) {
	v, p := structured(in)
	return strings.ToLower(v), p
}

// structured is StructuredField with the value as written.
func structured(in string) (string, map[string]string) {
	segs := splitParams(in)
	if len(segs) == 0 {
		return "", map[string]string{}
	}
	var c paramCollector
	for i, s := range segs[1:] {
		if i == maxParams {
			break
		}
		c.add(s)
	}
	return strings.TrimSpace(segs[0]), c.resolve()
}

func splitParams(in string) []string {
	var segs []string
	var cur strings.Builder
	inQuote, escaped := false, false
	for _, r := range in {
		switch {
		case escaped:
			escaped = false
		case inQuote && r == '\\':
			escaped = true
		case r == '"':
			inQuote = !inQuote
		case r == ';' && !inQuote:
			segs = append(segs, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	return append(segs, cur.String())
}

type piece struct {
	index    int
	extended bool
	text     string
}

type paramCollector struct {
	plain  map[string]string
	pieces map[string][]piece
}

// Parameters is a parameter list given as names and values (as an IMAP BODYSTRUCTURE gives a
// part's) read as a header's: by lowercase name, with RFC 2231 continuations and charsets joined.
// At most maxParams are read.
func Parameters(pairs [][2]string) map[string]string {
	var c paramCollector
	for i, p := range pairs {
		if i == maxParams {
			break
		}
		c.addPair(p[0], p[1])
	}
	return c.resolve()
}

// FileName is a part's file name from its Content-Disposition's and Content-Type's parameters as
// StructuredField or Parameters read them: the disposition's filename, else the type's name, its
// RFC 2047 words decoded and its path and control characters taken out; "" when there is none.
func FileName(disposition, typ map[string]string) string { return attachmentName(disposition, typ) }

func (c *paramCollector) add(seg string) {
	eq := strings.IndexByte(seg, '=')
	if eq < 0 {
		return
	}
	c.addPair(seg[:eq], unquote(seg[eq+1:]))
}

// addPair adds the parameter named key, its value unquoted.
func (c *paramCollector) addPair(key, value string) {
	if c.plain == nil {
		c.plain, c.pieces = map[string]string{}, map[string][]piece{}
	}
	key = strings.ToLower(strings.TrimSpace(key))
	extended := false
	if strings.HasSuffix(key, "*") {
		extended = true
		key = key[:len(key)-1]
	}
	if star := strings.LastIndexByte(key, '*'); star >= 0 {
		if n, err := strconv.Atoi(key[star+1:]); err == nil && n >= 0 && n < 64 && isDigits(key[star+1:]) {
			base := key[:star]
			c.pieces[base] = append(c.pieces[base], piece{n, extended, value})
			return
		}
	}
	switch {
	case extended:
		c.pieces[key] = append(c.pieces[key], piece{0, true, value})
	default:
		if _, set := c.plain[key]; !set {
			c.plain[key] = value
		}
	}
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func unquote(raw string) string {
	t := strings.TrimSpace(raw)
	if !strings.HasPrefix(t, "\"") {
		return t
	}
	var out strings.Builder
	escaped := false
	for _, r := range t[1:] {
		switch {
		case escaped:
			out.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			return out.String()
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

func (c *paramCollector) resolve() map[string]string {
	out := map[string]string{}
	for k, v := range c.plain {
		out[k] = v
	}
	for name, list := range c.pieces {
		sort.SliceStable(list, func(i, j int) bool { return list[i].index < list[j].index })
		// A section given twice counts once, the first.
		list = slices.CompactFunc(list, func(a, b piece) bool { return a.index == b.index })
		out[name] = joinPieces(list)
	}
	return out
}

func joinPieces(list []piece) string {
	var b []byte
	label := ""
	for i, p := range list {
		if !p.extended {
			b = append(b, p.text...)
			continue
		}
		text := p.text
		if i == 0 && p.index == 0 { // a charset is said by section 0 only
			if parts := strings.SplitN(text, "'", 3); len(parts) == 3 {
				label, text = parts[0], parts[2]
			}
		}
		b = append(b, percentDecode(text)...)
	}
	return DecodeCharset(b, label)
}

func percentDecode(s string) []byte {
	in := []byte(s)
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); {
		if in[i] == '%' && i+2 < len(in) {
			if hi, ok := textcodec.HexDigit(in[i+1]); ok {
				if lo, ok := textcodec.HexDigit(in[i+2]); ok {
					out = append(out, hi<<4|lo)
					i += 3
					continue
				}
			}
		}
		out = append(out, in[i])
		i++
	}
	return out
}
