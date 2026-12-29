// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
)

// Details is what the app shows of a card's fields.
func Details(f vcard.Fields) model.ContactDetails {
	d := model.ContactDetails{
		GivenName: f.GivenName, FamilyName: f.FamilyName, DisplayName: f.FormattedName,
		Organization: f.Organization, Title: f.Title, Note: f.Note,
	}
	for _, e := range f.Emails {
		d.Emails = append(d.Emails, model.Labeled{Label: e.Label, Value: e.Value, Origin: e.Origin})
	}
	for _, p := range f.Phones {
		d.Phones = append(d.Phones, model.Labeled{Label: p.Label, Value: p.Value, Origin: p.Origin})
	}
	for _, a := range f.Addresses {
		d.Addresses = append(d.Addresses, model.PostalAddress{Label: a.Label, Street: a.Street, Locality: a.Locality,
			Region: a.Region, PostalCode: a.PostalCode, Country: a.Country, Origin: a.Origin})
	}
	return d
}

// Fields is the card fields of details, with photo.
func Fields(d model.ContactDetails, photo []byte) vcard.Fields {
	f := vcard.Fields{
		GivenName: d.GivenName, FamilyName: d.FamilyName, FormattedName: d.DisplayName,
		Organization: d.Organization, Title: d.Title, Note: d.Note, Photo: photo,
	}
	for _, e := range d.Emails {
		f.Emails = append(f.Emails, vcard.LabeledValue{Label: e.Label, Value: e.Value, Origin: e.Origin})
	}
	for _, p := range d.Phones {
		f.Phones = append(f.Phones, vcard.LabeledValue{Label: p.Label, Value: p.Value, Origin: p.Origin})
	}
	for _, a := range d.Addresses {
		f.Addresses = append(f.Addresses, vcard.Address{Label: a.Label, Street: a.Street, Locality: a.Locality,
			Region: a.Region, PostalCode: a.PostalCode, Country: a.Country, Origin: a.Origin})
	}
	return f
}

// Written is the fields as a card is written with them. FN is required (RFC 6350, and 3.0 too):
// without a display name it is the details' name.
func Written(d model.ContactDetails, photo []byte) vcard.Fields {
	f := Fields(d, photo)
	if strings.TrimFunc(f.FormattedName, unicode.IsSpace) == "" {
		f.FormattedName = d.Name()
	}
	return f
}

// newUID is a fresh urn:uuid UID for a new card.
func newUID() string {
	return "urn:uuid:" + newUUID()
}

// newUUID is a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewCard is a new vCard 4.0 of details, with a fresh urn:uuid UID.
func NewCard(d model.ContactDetails) vcard.Card {
	card := vcard.Card{Version: "4.0", Properties: []vcard.Property{{Name: "UID", Value: newUID()}}}
	return card.Applying(Written(d, nil))
}

// ContactFrom is the details and inline photo a card holds.
func ContactFrom(card vcard.Card) (model.ContactDetails, []byte) {
	f := card.Fields()
	return Details(f), f.Photo
}

// Write is the card for contact, as it goes to the server: base (the card as the server last
// gave it; nil for a new one) with the contact's details and photo brought into it, everything
// else kept as it came, and REV set to now.
func Write(contact model.Contact, base *vcard.Card, now time.Time) []byte {
	if base == nil {
		card := NewCard(contact.Details)
		if len(contact.Photo) > 0 {
			card = card.Applying(Written(contact.Details, contact.Photo))
		}
		return vcard.Write(Revised(card, now))
	}
	return vcard.Write(Revised(base.Applying(Written(contact.Details, contact.Photo)), now))
}

// Merged is the server's fields with the owner's changes since base laid over them: a field the
// owner left as it was in base keeps what the server has now.
func Merged(base, ours, server vcard.Fields) vcard.Fields {
	result := server
	take := func(dst *string, o, b string) {
		if o != b {
			*dst = o
		}
	}
	take(&result.GivenName, ours.GivenName, base.GivenName)
	take(&result.FamilyName, ours.FamilyName, base.FamilyName)
	take(&result.FormattedName, ours.FormattedName, base.FormattedName)
	take(&result.Organization, ours.Organization, base.Organization)
	take(&result.Title, ours.Title, base.Title)
	take(&result.Note, ours.Note, base.Note)
	if !bytes.Equal(ours.Photo, base.Photo) {
		result.Photo = ours.Photo
	}
	result.Emails = takeList(base.Emails, ours.Emails, server.Emails, vcard.LabeledValue.Equal, func(l *vcard.LabeledValue) { l.Origin = nil })
	result.Phones = takeList(base.Phones, ours.Phones, server.Phones, vcard.LabeledValue.Equal, func(l *vcard.LabeledValue) { l.Origin = nil })
	result.Addresses = takeList(base.Addresses, ours.Addresses, server.Addresses, vcard.Address.Equal, func(a *vcard.Address) { a.Origin = nil })
	return result
}

// takeList is our list when we changed it. Where its entries were read from points into the base
// card, so over a server card whose list changed meanwhile they are matched by value instead.
// Entries count as equal by what they say and where they were read from, as Swift's do.
func takeList[T any](base, ours, server []T, equal func(T, T) bool, forget func(*T)) []T {
	same := func(a, b []T) bool { return slices.EqualFunc(a, b, equal) && sameOrigins(a, b) }
	if same(ours, base) {
		return server
	}
	list := slices.Clone(ours)
	if !same(server, base) {
		for i := range list {
			forget(&list[i])
		}
	}
	return list
}

// sameOrigins is whether two lists' entries were read from the same places.
func sameOrigins[T any](a, b []T) bool {
	origin := func(v any) *int {
		switch e := v.(type) {
		case vcard.LabeledValue:
			return e.Origin
		case vcard.Address:
			return e.Origin
		}
		return nil
	}
	for i := range a {
		x, y := origin(a[i]), origin(b[i])
		if (x == nil) != (y == nil) || (x != nil && *x != *y) {
			return false
		}
	}
	return true
}

// Revised is the card with REV set to at (replacing any REV it had, in the first one's place).
func Revised(card vcard.Card, at time.Time) vcard.Card {
	stamp := vcard.Property{Name: "REV", Value: at.UTC().Format("20060102T150405Z")}
	place := slices.IndexFunc(card.Properties, func(p vcard.Property) bool { return p.Name == "REV" })
	props := slices.DeleteFunc(slices.Clone(card.Properties), func(p vcard.Property) bool { return p.Name == "REV" })
	if place < 0 || place > len(props) {
		place = len(props)
	}
	card.Properties = slices.Insert(props, place, stamp)
	return card
}
