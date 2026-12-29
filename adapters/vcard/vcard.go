// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// The bounds on vCards from a server (DAVLimits.swift).
const (
	// MaxBytes is one vCard resource.
	MaxBytes = 1 << 20
	// MaxProperties is the properties in one card.
	MaxProperties = 2_000
	// MaxLineBytes is one unfolded content line; an inline photo has its own allowance.
	MaxLineBytes = 256 << 10
	// MaxPhotoBytes is an inline photo, decoded.
	MaxPhotoBytes = 512 << 10
	// MaxCards is the cards in one resource.
	MaxCards = 16
)

// Limits is the bounds a reader holds a resource to; DefaultLimits is the ones above.
type Limits struct {
	MaxBytes      int
	MaxProperties int
	MaxLineBytes  int
	MaxPhotoBytes int
	MaxCards      int
	// MaxPhotoSide is the most pixels a photo may have on either side.
	MaxPhotoSide int
}

// DefaultLimits is the bounds Read and SafePhoto hold to.
func DefaultLimits() Limits {
	return Limits{MaxBytes: MaxBytes, MaxProperties: MaxProperties, MaxLineBytes: MaxLineBytes,
		MaxPhotoBytes: MaxPhotoBytes, MaxCards: MaxCards, MaxPhotoSide: MaxPhotoSide}
}

// Why a card could not be read. No error carries card text.
var (
	ErrMalformed = errors.New("vcard: the card is malformed")
	ErrTooLarge  = errors.New("vcard: the card is past a limit")
)

// Property is one property of a card.
type Property struct {
	Group string
	// Name is upper-cased.
	Name   string
	Params []ical.Parameter
	// Value is the text unescaped, except for structured and list properties (N, ADR, ORG,
	// CATEGORIES, NICKNAME, GENDER) and URI-like ones (PHOTO, URL, UID, ...), which keep their
	// file form.
	Value string
}

// Equal compares two properties field by field.
func (p Property) Equal(other Property) bool {
	return p.Group == other.Group && p.Name == other.Name && p.Value == other.Value && equalParams(p.Params, other.Params)
}

func equalParams(a, b []ical.Parameter) bool {
	return slices.EqualFunc(a, b, func(x, y ical.Parameter) bool { return x.Name == y.Name && slices.Equal(x.Values, y.Values) })
}

// types is the values of every TYPE parameter, in order.
func (p Property) types() []string {
	var out []string
	for _, param := range p.Params {
		if param.Name == "TYPE" {
			out = append(out, param.Values...)
		}
	}
	return out
}

// Card is one vCard.
type Card struct {
	// Version is "3.0" or "4.0".
	Version string
	// Properties is everything but BEGIN, VERSION and END, in file order.
	Properties []Property
}

// Equal compares two cards.
func (c Card) Equal(other Card) bool {
	return c.Version == other.Version && slices.EqualFunc(c.Properties, other.Properties, Property.Equal)
}

// UID is the card's UID; empty when it has none.
func (c Card) UID() string {
	if p, ok := c.first("UID"); ok {
		return p.Value
	}
	return ""
}

// IsGroup reports a contact group (KIND:group, or Apple's X-ADDRESSBOOKSERVER-KIND).
func (c Card) IsGroup() bool {
	return slices.ContainsFunc(c.Properties, func(p Property) bool {
		return (p.Name == "KIND" || p.Name == "X-ADDRESSBOOKSERVER-KIND") && strings.ToLower(p.Value) == "group"
	})
}

func (c Card) first(name string) (Property, bool) {
	for _, p := range c.Properties {
		if p.Name == name {
			return p, true
		}
	}
	return Property{}, false
}
