// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// Write writes a card in its own version (4.0, else 3.0), with CRLF line ends, folded at 75
// octets on character boundaries.
func Write(card Card) []byte {
	version := "3.0"
	if card.Version == "4.0" {
		version = "4.0"
	}
	out := ical.AppendLine(nil, "BEGIN:VCARD")
	out = ical.AppendLine(out, "VERSION:"+version)
	for _, p := range card.Properties {
		if text, ok := serialize(p); ok {
			out = ical.AppendLine(out, text)
		}
	}
	return ical.AppendLine(out, "END:VCARD")
}

func serialize(p Property) (string, bool) {
	name := ical.Token(p.Name)
	if name == "" {
		return "", false
	}
	var b strings.Builder
	if group := ical.Token(p.Group); group != "" {
		b.WriteString(group + ".")
	}
	b.WriteString(name)
	b.WriteString(ical.ParamText(p.Params, false))
	binary := slices.ContainsFunc(p.Params, func(q ical.Parameter) bool {
		return q.Name == "ENCODING" && slices.ContainsFunc(q.Values, func(v string) bool {
			v = strings.ToUpper(v)
			return v == "B" || v == "BASE64"
		})
	})
	value := ical.Clean(p.Value)
	b.WriteByte(':')
	if binary || keepsFileForm(p.Name) {
		b.WriteString(strings.ReplaceAll(value, "\n", ""))
	} else {
		b.WriteString(ical.Escape(value))
	}
	return b.String(), true
}
