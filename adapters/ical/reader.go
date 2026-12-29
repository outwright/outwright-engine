// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Read reads the VCALENDAR of one calendar resource.
func Read(data []byte) (Component, error) { return ReadWith(data, DefaultLimits()) }

// ReadPublished reads the VCALENDAR of a whole published calendar (a subscription): one file, so
// larger caps.
func ReadPublished(data []byte) (Component, error) { return ReadPublishedWith(data, DefaultLimits()) }

func read(data []byte, limits Limits, maxBytes, maxComponents int) (Component, error) {
	if len(data) > maxBytes {
		return Component{}, ErrTooLarge
	}
	lines, ok := Unfold(data, min(maxBytes, MaxLineBytes), nil)
	if !ok {
		return Component{}, ErrTooLarge
	}
	b := builder{limits: limits, limit: maxComponents, entries: len(data)/EntryBytes + EntrySlack}
	for _, line := range lines {
		parsed, ok := ParseLineWithin(line, false, limits.MaxLineParameters)
		if !ok {
			continue
		}
		if err := b.accept(parsed, line); err != nil {
			return Component{}, err
		}
	}
	return b.finish()
}

// builder builds the tree with a stack of open components.
type builder struct {
	limits Limits
	limit  int
	stack  []Component
	root   *Component
	count  int
	// entries is how many more properties and parameter values may be kept.
	entries int
}

func (b *builder) accept(line Line, raw []byte) error {
	value := Decode(bytes.ReplaceAll(line.Value, []byte{0}, nil))
	switch line.Name {
	case "BEGIN":
		return b.begin(strings.ToUpper(trimBlanks(value)))
	case "END":
		return b.end(strings.ToUpper(trimBlanks(value)))
	}
	if len(b.stack) == 0 {
		return ErrMalformed
	}
	top := &b.stack[len(b.stack)-1]
	if len(top.Properties) >= b.limits.MaxProperties {
		return ErrTooLarge
	}
	b.entries -= entries(line.Params)
	if b.entries < 0 {
		return ErrTooLarge
	}
	p := Property{Group: line.Group, Name: line.Name, Params: line.Params, Value: value}
	keepAsRead(&p, raw)
	top.Properties = append(top.Properties, p)
	return nil
}

// entries is what a property with params counts toward a read's entries: itself, and each
// parameter value (a parameter without one counting as one).
func entries(params []Parameter) int {
	n := 1
	for _, p := range params {
		n += max(len(p.Values), 1)
	}
	return n
}

// keepAsRead keeps the line as read where writing the fields would give other bytes, and the
// line can go back in a file: valid UTF-8, no CR and no NUL.
func keepAsRead(p *Property, raw []byte) {
	canonical, ok := serialize(*p)
	if !ok || string(raw) == canonical || !utf8.Valid(raw) || bytes.ContainsAny(raw, "\r\x00") {
		return
	}
	p.asRead = string(raw)
}

func trimBlanks(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r == '\t' || unicode.Is(unicode.Zs, r) })
}

func (b *builder) begin(name string) error {
	if name == "" || b.root != nil {
		return ErrMalformed
	}
	if len(b.stack) == 0 && name != "VCALENDAR" {
		return ErrMalformed
	}
	if len(b.stack) >= b.limits.MaxDepth {
		return ErrTooLarge
	}
	b.count++
	if b.count > b.limit {
		return ErrTooLarge
	}
	if name == "VALARM" && len(b.stack) > 0 {
		if parent := b.stack[len(b.stack)-1]; parent.Name == "VEVENT" {
			alarms := 0
			for _, c := range parent.Components {
				if c.Name == "VALARM" {
					alarms++
				}
			}
			if alarms >= b.limits.MaxAlarms {
				return ErrTooLarge
			}
		}
	}
	b.stack = append(b.stack, Component{Name: name})
	return nil
}

func (b *builder) end(name string) error {
	if len(b.stack) == 0 || b.stack[len(b.stack)-1].Name != name {
		return ErrMalformed
	}
	top := b.stack[len(b.stack)-1]
	b.stack = b.stack[:len(b.stack)-1]
	// What the component keeps, without the room appending left over.
	top.Properties = slices.Clone(top.Properties)
	if len(b.stack) > 0 {
		parent := &b.stack[len(b.stack)-1]
		parent.Components = append(parent.Components, top)
	} else {
		b.root = &top
	}
	return nil
}

func (b *builder) finish() (Component, error) {
	if len(b.stack) != 0 || b.root == nil {
		return Component{}, ErrMalformed
	}
	return *b.root, nil
}

// ReadWith is Read within limits.
func ReadWith(data []byte, limits Limits) (Component, error) {
	limits = limits.orDefaults()
	return read(data, limits, limits.MaxBytes, limits.MaxComponents)
}

// ReadPublishedWith is ReadPublished within limits.
func ReadPublishedWith(data []byte, limits Limits) (Component, error) {
	limits = limits.orDefaults()
	return read(data, limits, limits.MaxFeedBytes, limits.MaxFeedComponents)
}
