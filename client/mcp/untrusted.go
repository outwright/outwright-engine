// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"strings"

	"github.com/outwright/outwright-engine/protocol"
)

// The frame around text someone else wrote, so an agent reads it as data.
const (
	untrustedOpen  = "<<untrusted>>"
	untrustedClose = "<<end>>"
)

// shimTrusted are the fields the shim adds itself: where a piece of a long text was cut.
var shimTrusted = []string{"cut"}

// trustedFields is the set of a command's trusted fields and the shim's own.
func trustedFields(trusted []string) map[string]bool {
	out := make(map[string]bool, len(trusted)+len(shimTrusted))
	for _, f := range append(append([]string{}, trusted...), shimTrusted...) {
		out[f] = true
	}
	return out
}

// frame wraps every string in a payload in the frame, at any depth, but under a trusted field
// name: deny by default, so a field nobody named, one added later too, is framed. A trusted name
// lets through a value and a list of values, never an object: one is opened and its fields framed
// by the same trust, so a trusted name that is also the key around an answer (an event's yes/no
// "invitation", calendar.invitation's whole answer) trusts nothing inside it. A field an object
// marks as someone else's (protocol.UntrustedFields) is framed whatever its name; the mark itself
// is framed as any field not trusted, since an object of someone else's could carry one.
func frame(v any, trusted map[string]bool) any {
	switch v := v.(type) {
	case string:
		return untrustedOpen + breakMarkers(v) + untrustedClose
	case map[string]any:
		marked := markedUntrusted(v)
		out := make(map[string]any, len(v))
		for k, val := range v {
			if trusted[k] && !marked[k] && plain(val) {
				out[k] = val
			} else {
				out[k] = frame(val, trusted)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			out[i] = frame(val, trusted)
		}
		return out
	default:
		return v
	}
}

// markedUntrusted is the fields an object marks as someone else's text (protocol.UntrustedFields),
// nil when it marks none.
func markedUntrusted(v map[string]any) map[string]bool {
	list, ok := v[protocol.UntrustedFields].([]any)
	if !ok {
		return nil
	}
	marked := make(map[string]bool, len(list))
	for _, item := range list {
		if name, ok := item.(string); ok {
			marked[name] = true
		}
	}
	return marked
}

// plain is a value with no fields in it: a string, number, yes/no or null, or a list of them.
func plain(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		return false
	case []any:
		for _, item := range v {
			if !plain(item) {
				return false
			}
		}
	}
	return true
}

// breakMarkers breaks up every "<<" in a text, so nothing in it reads as a marker. One pass is not
// enough: "<<<end>>" would leave "<<end>>" behind.
func breakMarkers(s string) string {
	for strings.Contains(s, "<<") {
		s = strings.ReplaceAll(s, "<<", "< <")
	}
	return s
}
