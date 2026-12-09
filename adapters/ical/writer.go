// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import "strings"

// Write writes a calendar with CRLF line ends, folded at 75 octets on character boundaries. A
// property still as read goes back as its line was; components deeper than MaxDepth, and
// properties without a usable name, are left out.
func Write(calendar Component) []byte {
	return appendComponent(nil, calendar, 1)
}

func appendComponent(out []byte, c Component, depth int) []byte {
	name := strings.ToUpper(Token(c.Name))
	if name == "" || depth > MaxDepth {
		return out
	}
	out = AppendLine(out, "BEGIN:"+name)
	for _, p := range c.Properties {
		if text, ok := serialize(p); ok {
			if p.stillAsRead(text) {
				text = p.asRead
			}
			out = AppendLine(out, text)
		}
	}
	for _, child := range c.Components {
		out = appendComponent(out, child, depth+1)
	}
	return AppendLine(out, "END:"+name)
}

// stillAsRead is whether a property whose fields write as text still has the fields it was read
// with: its line as read, read again, writes as text too.
func (p Property) stillAsRead(text string) bool {
	if p.asRead == "" {
		return false
	}
	line, ok := ParseLine([]byte(p.asRead), false)
	if !ok {
		return false
	}
	canonical, ok := serialize(Property{Group: line.Group, Name: line.Name, Params: line.Params, Value: Decode(line.Value)})
	return ok && canonical == text
}

// valueCleaner drops CR and NUL from a value and writes a line break as \n.
var valueCleaner = strings.NewReplacer("\r", "", "\x00", "", "\n", "\\n")

// serialize is a property's line from its fields. CR and NUL never reach the file; a line break
// inside a value becomes \n.
func serialize(p Property) (string, bool) {
	name := strings.ToUpper(Token(p.Name))
	if name == "" || name == "BEGIN" || name == "END" {
		return "", false
	}
	value := p.Value
	if strings.ContainsAny(value, "\r\x00\n") {
		value = valueCleaner.Replace(value)
	}
	group := ""
	if g := Token(p.Group); g != "" {
		group = g + "."
	}
	return group + name + ParamText(p.Params, true) + ":" + value, true
}
