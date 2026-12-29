// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// Header is one header field, unfolded.
type Header struct {
	Name, Value string
}

// headers are a message's or a part's fields, the first of each name found by lowercase name.
type headers struct {
	fields []Header
	index  map[string]string
}

func newHeaders(fields []Header) headers {
	h := headers{fields: fields, index: map[string]string{}}
	for _, f := range fields {
		k := strings.ToLower(f.Name)
		if _, set := h.index[k]; !set {
			h.index[k] = f.Value
		}
	}
	return h
}

// get is the first field of a lowercase name, "" when there is none.
func (h headers) get(name string) string { return h.index[name] }

func (h headers) has(name string) bool {
	_, ok := h.index[name]
	return ok
}

// headerBlock is a header read from a message or part, and where its body starts.
type headerBlock struct {
	headers
	bodyStart int
}

// nextLine is the line at start: where its text ends, before CR LF, and where the next begins.
func nextLine(buf []byte, start, end int) (contentEnd, next int) {
	stop := min(end, len(buf))
	i := max(start, 0)
	origin := i
	for ; i < stop; i++ {
		if buf[i] == '\n' {
			if i > origin && buf[i-1] == '\r' {
				return i - 1, i + 1
			}
			return i, i + 1
		}
	}
	return stop, stop
}

// lineText is header bytes as text: UTF-8 when they are, Latin-1 otherwise.
func lineText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return textcodec.Latin1(b)
}

// parseHeaderBlock reads fields from start up to the first blank line (or end), unfolding them.
// A header longer than limit is ErrTooLarge.
func parseHeaderBlock(buf []byte, start, end, limit int) (headerBlock, error) {
	stop := min(end, len(buf))
	origin := max(start, 0)
	cursor := origin
	var fields []Header
	var cur []byte
	bodyStart, headerEnd := stop, stop
	flush := func() {
		defer func() { cur = cur[:0] }()
		colon := strings.IndexByte(string(cur), ':')
		if colon <= 0 {
			return
		}
		// A field name is printable ASCII (RFC 5322 § 2.2): only ASCII space and tab around it are
		// dropped, so a name led by a Unicode space is never taken for another field's.
		name := strings.Trim(lineText(cur[:colon]), " \t")
		if name == "" {
			return
		}
		fields = append(fields, Header{Name: name, Value: strings.Trim(lineText(cur[colon+1:]), " \t")})
	}
	for cursor < stop {
		if cursor-origin > limit {
			return headerBlock{}, ErrTooLarge
		}
		contentEnd, next := nextLine(buf, cursor, stop)
		if contentEnd == cursor {
			bodyStart, headerEnd = next, cursor
			break
		}
		if first := buf[cursor]; (first == ' ' || first == '\t') && len(cur) > 0 {
			cur = appendCounted("header", cur, buf[cursor:contentEnd])
		} else {
			flush()
			cur = appendCounted("header", cur, buf[cursor:contentEnd])
		}
		cursor = next
	}
	flush()
	if headerEnd-origin > limit {
		return headerBlock{}, ErrTooLarge
	}
	return headerBlock{headers: newHeaders(fields), bodyStart: bodyStart}, nil
}
