// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strings"
)

// Property is one content line of an iCalendar component. A property read from a file keeps its
// line as read, and is written back byte for byte while its fields are as read.
type Property struct {
	Group string
	// Name is upper-cased.
	Name   string
	Params []Parameter
	// Value is as in the file, still escaped.
	Value string
	// asRead is the line as read, kept when writing the fields would give other bytes. What the
	// fields as read write as is worked out from it when the property is written, not kept.
	asRead string
}

// NewProperty is a property with a value as it goes in the file.
func NewProperty(name, value string, params ...Parameter) Property {
	return Property{Name: strings.ToUpper(name), Params: params, Value: value}
}

// TextProperty is a TEXT property: text is escaped into the value.
func TextProperty(name, text string, params ...Parameter) Property {
	return NewProperty(name, Escape(text), params...)
}

// Text is the value read as TEXT: escapes resolved.
func (p Property) Text() string { return Unescape(p.Value) }

// Param is the first value of the first parameter called name; empty when there is none.
func (p Property) Param(name string) string {
	v, _ := p.LookupParam(name)
	return v
}

// LookupParam is the first value of the first parameter called name, and whether it is there.
func (p Property) LookupParam(name string) (string, bool) {
	wanted := strings.ToUpper(name)
	for _, param := range p.Params {
		if param.Name == wanted {
			if len(param.Values) == 0 {
				return "", false
			}
			return param.Values[0], true
		}
	}
	return "", false
}

// Equal compares what the properties say; how a line was written in the file is not part of it.
func (p Property) Equal(other Property) bool {
	return p.Group == other.Group && p.Name == other.Name && p.Value == other.Value &&
		slices.EqualFunc(p.Params, other.Params, func(a, b Parameter) bool {
			return a.Name == b.Name && slices.Equal(a.Values, b.Values)
		})
}

// Component is a component (VCALENDAR, VEVENT, VTIMEZONE, VALARM, ...) with its properties and
// children, in file order. Editing one property leaves the rest as it was read.
type Component struct {
	// Name is upper-cased.
	Name       string
	Properties []Property
	Components []Component
}

// First is the first property called name.
func (c Component) First(name string) (Property, bool) {
	wanted := strings.ToUpper(name)
	for _, p := range c.Properties {
		if p.Name == wanted {
			return p, true
		}
	}
	return Property{}, false
}

// All is every property called name.
func (c Component) All(name string) []Property {
	wanted := strings.ToUpper(name)
	var out []Property
	for _, p := range c.Properties {
		if p.Name == wanted {
			out = append(out, p)
		}
	}
	return out
}

// Replacing swaps every property called name for replacement, which takes the place of the first
// of them (or goes last when there was none).
func (c Component) Replacing(name string, replacement ...Property) Component {
	wanted := strings.ToUpper(name)
	out := c
	out.Properties = make([]Property, 0, len(c.Properties)+len(replacement))
	placed := false
	for _, p := range c.Properties {
		if p.Name != wanted {
			out.Properties = append(out.Properties, p)
			continue
		}
		if !placed {
			out.Properties = append(out.Properties, replacement...)
			placed = true
		}
	}
	if !placed {
		out.Properties = append(out.Properties, replacement...)
	}
	return out
}

// Equal compares what the components say, all the way down.
func (c Component) Equal(other Component) bool {
	return c.Name == other.Name && slices.EqualFunc(c.Properties, other.Properties, Property.Equal) &&
		slices.EqualFunc(c.Components, other.Components, Component.Equal)
}
