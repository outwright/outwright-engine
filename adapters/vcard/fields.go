// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// LabeledValue is an EMAIL or TEL entry.
type LabeledValue struct {
	// Label is the first TYPE that says what the entry is for, lower-cased; empty when none.
	Label string
	Value string
	// Origin is where the entry was read from: its place among the card's properties of its
	// kind (nil for one added since). An edit is written back to that property, whatever else
	// changed.
	Origin *int
}

// Equal compares the entry itself; where it was read from is not part of it.
func (l LabeledValue) Equal(other LabeledValue) bool {
	return l.Label == other.Label && l.Value == other.Value
}

func (l LabeledValue) matchKey() string { return l.Value }
func (l LabeledValue) origin() *int     { return l.Origin }

// Address is an ADR entry.
type Address struct {
	Label      string
	Street     string
	Locality   string
	Region     string
	PostalCode string
	Country    string
	// Origin is where the address was read from, as for LabeledValue.Origin.
	Origin *int
}

// Equal compares the address itself; where it was read from is not part of it.
func (a Address) Equal(other Address) bool {
	return a.Label == other.Label && a.Street == other.Street && a.Locality == other.Locality &&
		a.Region == other.Region && a.PostalCode == other.PostalCode && a.Country == other.Country
}

func (a Address) matchKey() string {
	return strings.Join([]string{a.Street, a.Locality, a.Region, a.PostalCode, a.Country}, "\x1F")
}
func (a Address) origin() *int { return a.Origin }

// Fields is the part of a card the app shows and edits.
type Fields struct {
	GivenName     string
	FamilyName    string
	FormattedName string
	Organization  string
	// Title is TITLE: the job title.
	Title     string
	Note      string
	Emails    []LabeledValue
	Phones    []LabeledValue
	Addresses []Address
	// Photo is an inline photo only; a photo given as a URI is never read, let alone fetched. A
	// changed one is written inline (Applying); a card's photo at a URI is left as it is until
	// the owner gives it another. SafePhoto says whether it may be decoded.
	Photo []byte
}

// Text forms.

// structured is the properties whose value keeps its escaped file form, so components can be
// split.
var structured = map[string]bool{"N": true, "ADR": true, "ORG": true, "CATEGORIES": true, "NICKNAME": true, "GENDER": true}

// verbatim is the properties that are URIs or binary: no text escaping either way.
var verbatim = map[string]bool{
	"PHOTO": true, "LOGO": true, "SOUND": true, "KEY": true, "URL": true, "UID": true, "SOURCE": true, "MEMBER": true,
	"IMPP": true, "RELATED": true, "TZ": true, "GEO": true, "CALURI": true, "CALADRURI": true, "FBURL": true,
	"X-ADDRESSBOOKSERVER-MEMBER": true,
}

func keepsFileForm(name string) bool { return structured[name] || verbatim[name] }

// splitParts splits on ";" that is not escaped; the parts keep their escapes.
func splitParts(text string) []string {
	var parts []string
	var current strings.Builder
	escaped := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case escaped:
			current.WriteByte(c)
			escaped = false
		case c == '\\':
			current.WriteByte(c)
			escaped = true
		case c == ';':
			parts = append(parts, current.String())
			current.Reset()
		default:
			current.WriteByte(c)
		}
	}
	return append(parts, current.String())
}

func part(parts []string, i int) string {
	if i < len(parts) {
		return ical.Unescape(parts[i])
	}
	return ""
}

func padded(parts []string, n int) []string {
	for len(parts) < n {
		parts = append(parts, "")
	}
	return parts
}

// noiseTypes is the TYPE values that say nothing about what the entry is for.
var noiseTypes = map[string]bool{"pref": true, "internet": true}

func label(p Property) string {
	for _, t := range p.types() {
		if t = strings.ToLower(t); !noiseTypes[t] {
			return t
		}
	}
	return ""
}

// Fields reads the fields the app shows.
func (c Card) Fields() Fields { return c.FieldsWithin(DefaultLimits()) }

// FieldsWithin is Fields reading a photo no larger than limits allow.
func (c Card) FieldsWithin(limits Limits) Fields {
	var f Fields
	if n, ok := c.first("N"); ok {
		parts := splitParts(n.Value)
		f.FamilyName, f.GivenName = part(parts, 0), part(parts, 1)
	}
	if fn, ok := c.first("FN"); ok {
		f.FormattedName = fn.Value
	}
	if org, ok := c.first("ORG"); ok {
		f.Organization = part(splitParts(org.Value), 0)
	}
	if title, ok := c.first("TITLE"); ok {
		f.Title = title.Value
	}
	if note, ok := c.first("NOTE"); ok {
		f.Note = note.Value
	}
	for _, p := range c.Properties {
		switch p.Name {
		case "EMAIL":
			f.Emails = append(f.Emails, LabeledValue{Label: label(p), Value: p.Value, Origin: ptr(len(f.Emails))})
		case "TEL":
			f.Phones = append(f.Phones, LabeledValue{Label: label(p), Value: p.Value, Origin: ptr(len(f.Phones))})
		case "ADR":
			parts := splitParts(p.Value)
			f.Addresses = append(f.Addresses, Address{Label: label(p), Street: part(parts, 2), Locality: part(parts, 3),
				Region: part(parts, 4), PostalCode: part(parts, 5), Country: part(parts, 6), Origin: ptr(len(f.Addresses))})
		}
	}
	for _, p := range c.Properties {
		if p.Name == "PHOTO" {
			if photo, ok := inlinePhoto(p, limits.MaxPhotoBytes); ok {
				f.Photo = photo
				break
			}
		}
	}
	return f
}

func ptr(i int) *int { return &i }

// Applying is the card with FN, N, ORG, TITLE, EMAIL, TEL, ADR, NOTE and PHOTO brought to f. A
// field that did not change is left alone, and every other property stays as it came, in order.
func (c Card) Applying(f Fields) Card {
	old := c.Fields()
	props := slices.Clone(c.Properties)
	removedGroups := map[string]bool{}
	single := func(name, value string) func(*Property) (Property, bool) {
		return func(existing *Property) (Property, bool) {
			if value == "" {
				return Property{}, false
			}
			return rebuilt(existing, name, ical.Clean(value), nil), true
		}
	}
	updateSingle("FN", &props, old.FormattedName != f.FormattedName, single("FN", f.FormattedName))
	updateSingle("NOTE", &props, old.Note != f.Note, single("NOTE", f.Note))
	updateSingle("TITLE", &props, old.Title != f.Title, single("TITLE", f.Title))
	if !bytes.Equal(old.Photo, f.Photo) {
		props = c.withPhoto(f.Photo, props)
	}
	updateSingle("N", &props, old.FamilyName != f.FamilyName || old.GivenName != f.GivenName, func(existing *Property) (Property, bool) {
		var parts []string
		if existing != nil {
			parts = splitParts(existing.Value)
		}
		parts = padded(parts, 5)
		parts[0], parts[1] = ical.Escape(f.FamilyName), ical.Escape(f.GivenName)
		if !slices.ContainsFunc(parts, func(s string) bool { return s != "" }) {
			return Property{}, false
		}
		return rebuilt(existing, "N", strings.Join(parts, ";"), nil), true
	})
	updateSingle("ORG", &props, old.Organization != f.Organization, func(existing *Property) (Property, bool) {
		parts := []string{""}
		if existing != nil {
			parts = splitParts(existing.Value)
		}
		if f.Organization == "" && (existing == nil || len(parts) <= 1) {
			return Property{}, false
		}
		parts[0] = ical.Escape(f.Organization)
		return rebuilt(existing, "ORG", strings.Join(parts, ";"), nil), true
	})
	updateList("EMAIL", &props, removedGroups, old.Emails, f.Emails, LabeledValue.Equal, func(existing *Property, item LabeledValue) Property {
		return rebuilt(existing, "EMAIL", ical.Clean(item.Value), &item.Label)
	})
	updateList("TEL", &props, removedGroups, old.Phones, f.Phones, LabeledValue.Equal, func(existing *Property, item LabeledValue) Property {
		return rebuilt(existing, "TEL", ical.Clean(item.Value), &item.Label)
	})
	updateList("ADR", &props, removedGroups, old.Addresses, f.Addresses, Address.Equal, func(existing *Property, item Address) Property {
		var parts []string
		if existing != nil {
			parts = splitParts(existing.Value)
		}
		parts = padded(parts, 7)
		parts[2], parts[3], parts[4] = ical.Escape(item.Street), ical.Escape(item.Locality), ical.Escape(item.Region)
		parts[5], parts[6] = ical.Escape(item.PostalCode), ical.Escape(item.Country)
		return rebuilt(existing, "ADR", strings.Join(parts, ";"), &item.Label)
	})
	for group := range removedGroups {
		if !slices.ContainsFunc(props, func(p Property) bool { return p.Group == group && p.Name != "X-ABLABEL" }) {
			props = slices.DeleteFunc(props, func(p Property) bool { return p.Group == group })
		}
	}
	return Card{Version: c.Version, Properties: props}
}

// rebuilt is a property built from existing (keeping its group and parameters) with a new value. A
// changed label replaces only the TYPE value that was the label; the other types stay.
func rebuilt(existing *Property, name, value string, newLabel *string) Property {
	p := Property{Name: name, Value: value}
	old := ""
	if existing != nil {
		p = *existing
		p.Params = cloneParams(existing.Params)
		p.Value = value
		old = label(*existing)
	}
	if newLabel == nil || *newLabel == old {
		return p
	}
	l := *newLabel
	for i, param := range p.Params {
		if param.Name != "TYPE" || old == "" {
			continue
		}
		place := slices.IndexFunc(param.Values, func(v string) bool { return strings.ToLower(v) == old })
		if place < 0 {
			continue
		}
		values := slices.Clone(param.Values)
		if l == "" {
			values = slices.Delete(values, place, place+1)
		} else {
			values[place] = l
		}
		if len(values) == 0 {
			p.Params = slices.Delete(p.Params, i, i+1)
		} else {
			p.Params[i].Values = values
		}
		return p
	}
	if l == "" {
		return p
	}
	if i := slices.IndexFunc(p.Params, func(q ical.Parameter) bool { return q.Name == "TYPE" }); i >= 0 {
		p.Params[i].Values = append([]string{l}, p.Params[i].Values...)
	} else {
		p.Params = append([]ical.Parameter{{Name: "TYPE", Values: []string{l}}}, p.Params...)
	}
	return p
}

func cloneParams(params []ical.Parameter) []ical.Parameter {
	out := slices.Clone(params)
	for i := range out {
		out[i].Values = slices.Clone(out[i].Values)
	}
	return out
}

func updateSingle(name string, props *[]Property, changed bool, build func(*Property) (Property, bool)) {
	if !changed {
		return
	}
	i := slices.IndexFunc(*props, func(p Property) bool { return p.Name == name })
	var existing *Property
	if i >= 0 {
		existing = &(*props)[i]
	}
	built, ok := build(existing)
	switch {
	case i >= 0 && ok:
		(*props)[i] = built
	case i >= 0:
		*props = slices.Delete(*props, i, i+1)
	case ok:
		*props = append(*props, built)
	}
}

// listEntry is an entry of a list field (EMAIL, TEL, ADR): matchKey is the entry without its
// label, so a relabelled entry is still found as the same one.
type listEntry interface {
	matchKey() string
	origin() *int
}

// updateList brings the name properties from old to new. Entries are matched first by origin
// (the property an entry was read from), then by being equal, then by matchKey (the same value
// under another label), then in order; a matched entry keeps its own property (group,
// parameters), an unmatched old one is removed and an unmatched new one added after the last.
func updateList[T listEntry](name string, props *[]Property, removedGroups map[string]bool, fullOld, next []T,
	equal func(T, T) bool, build func(*Property, T) Property) {
	if slices.EqualFunc(fullOld, next, equal) {
		return
	}
	var indices []int
	for i, p := range *props {
		if p.Name == name {
			indices = append(indices, i)
		}
	}
	old := fullOld[:min(len(fullOld), len(indices))]
	match := matchEntries(old, next, equal)
	for newIndex, oldIndex := range match {
		if !equal(old[oldIndex], next[newIndex]) {
			at := indices[oldIndex]
			(*props)[at] = build(&(*props)[at], next[newIndex])
		}
	}
	matchedOld := map[int]bool{}
	for _, oldIndex := range match {
		matchedOld[oldIndex] = true
	}
	var added []Property
	for newIndex := range next {
		if _, ok := match[newIndex]; !ok {
			added = append(added, build(nil, next[newIndex]))
		}
	}
	at := len(*props)
	if len(indices) > 0 {
		at = indices[len(indices)-1] + 1
	}
	*props = slices.Insert(*props, at, added...)
	for oldIndex := len(old) - 1; oldIndex >= 0; oldIndex-- {
		if matchedOld[oldIndex] {
			continue
		}
		i := indices[oldIndex]
		if g := (*props)[i].Group; g != "" {
			removedGroups[g] = true
		}
		*props = slices.Delete(*props, i, i+1)
	}
}

// matchEntries maps new positions to old ones: entries read from an old one, then equal
// entries, then entries with the same key, then the rest in order.
func matchEntries[T listEntry](old, next []T, equal func(T, T) bool) map[int]int {
	result := map[int]int{}
	used := map[int]bool{}
	for newIndex, item := range next {
		o := item.origin()
		if o == nil || *o < 0 || *o >= len(old) || used[*o] {
			continue
		}
		result[newIndex] = *o
		used[*o] = true
	}
	for _, byKey := range []bool{false, true} {
		for newIndex, wanted := range next {
			if _, ok := result[newIndex]; ok {
				continue
			}
			for oldIndex := range old {
				if used[oldIndex] {
					continue
				}
				if (byKey && old[oldIndex].matchKey() == wanted.matchKey()) || (!byKey && equal(old[oldIndex], wanted)) {
					result[newIndex] = oldIndex
					used[oldIndex] = true
					break
				}
			}
		}
	}
	var freeOld, freeNew []int
	for oldIndex := range old {
		if !used[oldIndex] {
			freeOld = append(freeOld, oldIndex)
		}
	}
	for newIndex := range next {
		if _, ok := result[newIndex]; !ok {
			freeNew = append(freeNew, newIndex)
		}
	}
	for i := range min(len(freeOld), len(freeNew)) {
		result[freeNew[i]] = freeOld[i]
	}
	return result
}
