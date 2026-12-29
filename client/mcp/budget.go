// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// answerBudget is the most characters one tool answer carries. A client takes a result only up
// to a limit and drops a larger one without a word, so a longer answer is cut into pages.
const answerBudget = 24000

// pageCursor is the shim's own cursor, for every page it gives: the daemon's cursor for that
// page, and how many of its items were already given.
type pageCursor struct {
	// Call is the call that gave it (callKey): a cursor goes on only for that tool and arguments.
	Call   string `json:"k,omitempty"`
	Daemon string `json:"c,omitempty"`
	Skip   int    `json:"s"`
	// Field and Off are where the next piece starts of an item too large alone: the byte offset
	// in its text field, or the index in its list field.
	Field string `json:"f,omitempty"`
	Off   int    `json:"o,omitempty"`
	// budget is the most characters one answer of this call carries; zero is answerBudget. It is
	// the server's, never in a cursor.
	budget int
}

// limit is the most characters one answer of the call carries.
func (p pageCursor) limit() int {
	if p.budget > 0 {
		return p.budget
	}
	return answerBudget
}

const cursorPrefix = "mcp1."

func (p pageCursor) String() string {
	b, _ := json.Marshal(p)
	return cursorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// errOtherCursor is a cursor sent back with another tool or other arguments than the call that
// gave it, or one no call gave.
const errOtherCursor = "the cursor is not one this call gave: call the tool again with the same arguments and the cursor it answered, or without a cursor"

// readCursor reads a cursor an agent sends back for the call key: the shim's own, or else the
// daemon's as it was. ok is false for one of the shim's that is garbled or another call's.
func readCursor(s, key string) (p pageCursor, ok bool) {
	p.Call = key
	if s == "" {
		return p, true
	}
	rest, ours := strings.CutPrefix(s, cursorPrefix)
	if !ours {
		p.Daemon = s
		return p, true
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || json.Unmarshal(b, &p) != nil || p.Skip < 0 || p.Off < 0 || p.Call != key {
		return pageCursor{}, false
	}
	return p, true
}

// callKey names a call by its tool and arguments, the cursor not among them.
func callKey(tool string, args map[string]string) string {
	names := make([]string, 0, len(args))
	for n := range args {
		names = append(names, n)
	}
	slices.Sort(names)
	h := sha256.New()
	_, _ = h.Write([]byte(tool))
	for _, n := range names {
		// Each name and value as JSON, so no two calls write the same bytes.
		b, _ := json.Marshal([]string{n, args[n]})
		_, _ = h.Write(b)
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:9])
}

// list finds the list a payload pages: the payload itself, or its longest list field. ok is
// false when there is none.
func list(v any) (items []any, set func([]any) any, ok bool) {
	switch v := v.(type) {
	case []any:
		return v, func(n []any) any { return n }, true
	case map[string]any:
		best, size := "", -1
		for k, val := range v {
			if l, isList := val.([]any); isList {
				// The largest, the first by name among equals, so every page cuts the same list.
				if b, _ := json.Marshal(l); len(b) > size || len(b) == size && k < best {
					best, size = k, len(b)
				}
			}
		}
		if best == "" {
			return nil, nil, false
		}
		return v[best].([]any), func(n []any) any {
			out := make(map[string]any, len(v))
			for k, val := range v {
				out[k] = val
			}
			out[best] = n
			return out
		}, true
	}
	return nil, nil, false
}

// largestField is the name of an item's largest text or list field, by its JSON size; "" when
// it has none.
func largestField(item any) string {
	obj, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	best, size := "", -1
	for k, v := range obj {
		switch v.(type) {
		case string, []any:
		default:
			continue
		}
		b, _ := json.Marshal(v)
		if len(b) > size || len(b) == size && k < best {
			best, size = k, len(b)
		}
	}
	return best
}

// fieldSize is a field's size as pieces count it: a text's bytes, a list's items.
func fieldSize(item any, field string) (int, bool) {
	obj, ok := item.(map[string]any)
	if !ok {
		return 0, false
	}
	switch v := obj[field].(type) {
	case string:
		return len(v), true
	case []any:
		return len(v), true
	}
	return 0, false
}

// fit is n as a piece of the field may end there: in a text moved back to a character's start.
func fit(item any, field string, n int) int {
	obj, _ := item.(map[string]any)
	if s, ok := obj[field].(string); ok {
		return boundary(s, n)
	}
	return n
}

// piece is an item with only the bytes (of a text) or items (of a list) from to to of its field
// (to -1: to its end), and, when that is not the whole field, a cut saying which of how many it
// holds.
func piece(item any, field string, from, to int) any {
	obj, isObject := item.(map[string]any)
	if !isObject {
		return item
	}
	var part any
	var size int
	switch v := obj[field].(type) {
	case string:
		size = len(v)
		if to < 0 || to > size {
			to = size
		}
		from = boundary(v, min(max(from, 0), to))
		part = v[from:to]
	case []any:
		size = len(v)
		if to < 0 || to > size {
			to = size
		}
		from = min(max(from, 0), to)
		part = v[from:to]
	default:
		return item
	}
	out := make(map[string]any, len(obj)+1)
	for k, v := range obj {
		out[k] = v
	}
	out[field] = part
	if from > 0 || to < size {
		out["cut"] = map[string]any{"field": field, "from": from, "to": to, "of": size}
	}
	return out
}

// boundary is n, moved back to the start of the character it falls in.
func boundary(s string, n int) int {
	n = min(max(n, 0), len(s))
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
