// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import "strings"

// Entity is one entity of a message as it was written (RFC 2045): its type, its header fields,
// its bytes and, for a multipart, its direct parts. For code that must judge a message by its
// structure (signed and encrypted messages).
type Entity struct {
	// Type is the Content-Type's value, lowercased; text/plain when there is none.
	Type string
	// Params are the Content-Type's parameters by lowercase name.
	Params  map[string]string
	Headers []Header
	// Raw is the entity's own bytes: its header block and body as written.
	Raw []byte
	// Body is the body with its transfer encoding undone.
	Body []byte
	// Parts are a multipart's direct parts, each read without parts of its own.
	Parts []*Entity
}

// ParseEntity is a message's root entity and its direct parts, within the limits.
func ParseEntity(b []byte, l Limits) (*Entity, error) {
	if len(b) == 0 {
		return nil, ErrNotAMessage
	}
	if len(b) > l.MessageBytes {
		return nil, ErrTooLarge
	}
	e, err := readEntity(newWalker(b, l), [2]int{0, len(b)}, true)
	if err != nil {
		return nil, err
	}
	if len(e.Headers) == 0 {
		return nil, ErrNotAMessage
	}
	return e, nil
}

func readEntity(w *walker, r [2]int, withParts bool) (*Entity, error) {
	start, end := max(min(r[0], len(w.buf)), 0), max(min(r[1], len(w.buf)), 0)
	block, err := parseHeaderBlock(w.buf, start, end, w.limits.HeaderBytes)
	if err != nil {
		return nil, err
	}
	value, params := StructuredField(block.get("content-type"))
	bodyStart := min(block.bodyStart, end)
	e := &Entity{Type: value, Params: params, Headers: block.fields, Raw: append([]byte(nil), w.buf[start:end]...),
		Body: decodeTransfer(append([]byte(nil), w.buf[bodyStart:end]...), block.get("content-transfer-encoding"))}
	if e.Type == "" {
		e.Type = "text/plain"
	}
	if b := params["boundary"]; withParts && strings.HasPrefix(value, "multipart/") && b != "" {
		children, err := w.split([2]int{bodyStart, end}, b)
		if err != nil {
			return nil, err
		}
		for _, c := range children {
			p, err := readEntity(w, c, false)
			if err != nil {
				return nil, err
			}
			e.Parts = append(e.Parts, p)
		}
	}
	return e, nil
}
