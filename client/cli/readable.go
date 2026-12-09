// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/protocol"
)

// first fields lead a card or a table, in this order; the rest follow alphabetically.
var leading = []string{"id", "name", "title", "address", "email", "account"}

// readable writes an answer that has no shape of its own as a person reads it: an object as
// "Label: value" lines, a list of objects as columns, a list of values on one line, nested
// objects indented. Someone else's text is kept on one line; times are said in the local zone.
func (r renderer) readable(payload json.RawMessage) {
	d := json.NewDecoder(bytes.NewReader(payload))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return
	}
	switch v := v.(type) {
	case map[string]any:
		r.card(v, "")
	case []any:
		r.list(v, "")
	case nil:
	default:
		fmt.Fprintln(r.out, scalar(v))
	}
}

// card writes an object's fields, one a line, those that hold more under their label.
func (r renderer) card(m map[string]any, indent string) {
	w := tabwriter.NewWriter(r.out, 0, 4, 1, ' ', 0)
	var later []string
	for _, k := range ordered(m) {
		switch v := m[k].(type) {
		case nil:
		case string:
			if v != "" {
				fmt.Fprintf(w, "%s%s:\t%s\n", indent, label(k), r.value(k, v))
			}
		case map[string]any:
			later = append(later, k)
		case []any:
			if len(v) == 0 {
				continue
			}
			if _, objects := v[0].(map[string]any); objects {
				later = append(later, k)
				continue
			}
			fmt.Fprintf(w, "%s%s:\t%s\n", indent, label(k), joined(v))
		default:
			fmt.Fprintf(w, "%s%s:\t%s\n", indent, label(k), scalar(v))
		}
	}
	_ = w.Flush()
	for _, k := range later {
		fmt.Fprintf(r.out, "%s%s:\n", indent, label(k))
		switch v := m[k].(type) {
		case map[string]any:
			r.card(v, indent+"  ")
		case []any:
			r.list(v, indent+"  ")
		}
	}
}

// list writes a list: objects as columns of their plain fields, anything else on one line.
func (r renderer) list(items []any, indent string) {
	var rows []map[string]any
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			rows = append(rows, m)
		}
	}
	if len(rows) != len(items) {
		fmt.Fprintln(r.out, indent+joined(items))
		return
	}
	var heads []string
	seen := map[string]bool{}
	for _, row := range rows {
		for _, k := range ordered(row) {
			switch row[k].(type) {
			case map[string]any, []any:
				continue
			}
			if !seen[k] {
				seen[k] = true
				heads = append(heads, k)
			}
		}
	}
	slices.SortStableFunc(heads, func(a, b string) int { return rank(a) - rank(b) })
	w := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	titles := make([]string, len(heads))
	for i, h := range heads {
		titles[i] = strings.ToUpper(label(h))
	}
	fmt.Fprintln(w, indent+strings.Join(titles, "\t"))
	for _, row := range rows {
		cells := make([]string, len(heads))
		for i, h := range heads {
			if v, ok := row[h]; ok && v != nil {
				cells[i] = cut(r.value(h, v), 60)
			}
		}
		fmt.Fprintln(w, indent+strings.Join(cells, "\t"))
	}
	_ = w.Flush()
}

// ordered is an object's keys: the leading ones first, the rest alphabetically.
func ordered(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return keys
}

// rank is where a key goes: the leading ones by their place, every other after them.
func rank(k string) int {
	if i := slices.Index(leading, k); i >= 0 {
		return i
	}
	return len(leading)
}

// label is a field's name as a person reads it: not_after is "Not after".
func label(k string) string {
	words := strings.ReplaceAll(oneLine(k), "_", " ")
	if words == "" {
		return words
	}
	r, size := utf8.DecodeRuneInString(words)
	return string(unicode.ToUpper(r)) + words[size:]
}

// joined is a list of values on one line.
func joined(items []any) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, scalar(it))
	}
	return strings.Join(parts, ", ")
}

// scalar is one value as a person reads it: yes or no, a number, a time in the local zone, or
// someone else's text on one line.
// accountFields are the fields that name an account, by its id.
var accountFields = map[string]bool{"account": true, "default_account": true}

// namesAnAccount is whether a payload names an account anywhere.
func namesAnAccount(payload json.RawMessage) bool {
	var v any
	if json.Unmarshal(payload, &v) != nil {
		return false
	}
	return holdsAccount(v)
}

func holdsAccount(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, val := range v {
			if _, isString := val.(string); isString && accountFields[k] || holdsAccount(val) {
				return true
			}
		}
	case []any:
		for _, val := range v {
			if holdsAccount(val) {
				return true
			}
		}
	}
	return false
}

// value is a field's value as a person reads it: an account by its address, else as scalar says.
func (r renderer) value(k string, v any) string {
	if s, ok := v.(string); ok && accountFields[k] {
		return oneLine(r.account(s))
	}
	return scalar(v)
}

func scalar(v any) string {
	switch v := v.(type) {
	case bool:
		if v {
			return "yes"
		}
		return "no"
	case json.Number:
		return v.String()
	case string:
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return protocol.Moment(t, now(), time.Local)
		}
		return oneLine(v)
	case map[string]any, []any:
		b, _ := json.Marshal(v)
		return oneLine(string(b))
	}
	return oneLine(fmt.Sprint(v))
}
