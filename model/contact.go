// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// AddressBookID is an address book's id in the store.
type AddressBookID int64

// ContactID is a contact's id in the store.
type ContactID int64

// AddressBook is one address book of an account.
type AddressBook struct {
	ID         AddressBookID `json:"id"`
	AccountID  AccountID     `json:"accountID"`
	Href       string        `json:"href"`
	Name       string        `json:"name"`
	IsReadOnly bool          `json:"isReadOnly,omitempty"`
}

// Labeled is a labeled entry of a contact: an email or a phone number.
type Labeled struct {
	Label string `json:"label"`
	Value string `json:"value"`
	// Origin is where the entry was read from in the server's card (its place among that card's
	// entries of its kind), so an edit goes back to that entry; nil for one added here.
	Origin *int `json:"origin,omitempty"`
}

// Equal compares the entry itself; where it was read from is not part of it.
func (l Labeled) Equal(other Labeled) bool { return l.Label == other.Label && l.Value == other.Value }

// PostalAddress is a contact's address.
type PostalAddress struct {
	Label      string `json:"label"`
	Street     string `json:"street"`
	Locality   string `json:"locality"`
	Region     string `json:"region"`
	PostalCode string `json:"postalCode"`
	Country    string `json:"country"`
	// Origin is where the address was read from, as for Labeled.Origin.
	Origin *int `json:"origin,omitempty"`
}

// Equal compares the address itself; where it was read from is not part of it.
func (p PostalAddress) Equal(other PostalAddress) bool {
	return p.Label == other.Label && p.Street == other.Street && p.Locality == other.Locality &&
		p.Region == other.Region && p.PostalCode == other.PostalCode && p.Country == other.Country
}

// ContactDetails is what the app shows and edits of a contact.
type ContactDetails struct {
	GivenName    string `json:"givenName,omitempty"`
	FamilyName   string `json:"familyName,omitempty"`
	DisplayName  string `json:"displayName,omitempty"`
	Organization string `json:"organization,omitempty"`
	// Title is the job title (vCard TITLE).
	Title     string          `json:"title,omitempty"`
	Note      string          `json:"note,omitempty"`
	Emails    []Labeled       `json:"emails,omitempty"`
	Phones    []Labeled       `json:"phones,omitempty"`
	Addresses []PostalAddress `json:"addresses,omitempty"`
}

// Equal compares the details; where entries were read from is not part of them.
func (c ContactDetails) Equal(other ContactDetails) bool {
	return c.GivenName == other.GivenName && c.FamilyName == other.FamilyName && c.DisplayName == other.DisplayName &&
		c.Organization == other.Organization && c.Title == other.Title && c.Note == other.Note &&
		slices.EqualFunc(c.Emails, other.Emails, Labeled.Equal) && slices.EqualFunc(c.Phones, other.Phones, Labeled.Equal) &&
		slices.EqualFunc(c.Addresses, other.Addresses, PostalAddress.Equal)
}

// Name is the display name, else given and family name, else the organisation, else the first
// address.
func (c ContactDetails) Name() string {
	if name := strings.TrimSpace(c.DisplayName); name != "" {
		return name
	}
	var person []string
	for _, part := range []string{c.GivenName, c.FamilyName} {
		if strings.TrimSpace(part) != "" {
			person = append(person, part)
		}
	}
	if name := strings.TrimSpace(strings.Join(person, " ")); name != "" {
		return name
	}
	if org := strings.TrimSpace(c.Organization); org != "" {
		return org
	}
	if len(c.Emails) > 0 {
		return strings.TrimSpace(c.Emails[0].Value)
	}
	return ""
}

// SortKey is the family name, else the name, lower-cased with diacritics folded, except å, ä and
// ö, which become "{", "|" and "}" so a plain byte order gives the Swedish alphabet (Z, then Å,
// Ä, Ö). At most 256 characters.
func (c ContactDetails) SortKey() string {
	base := strings.TrimSpace(c.FamilyName)
	if base == "" {
		base = c.Name()
	}
	return sortFolded(base)
}

// NameKey is the name shown, folded as SortKey folds it: the order a person sorts names in.
func (c ContactDetails) NameKey() string {
	return sortFolded(c.Name())
}

// sortFolded is text lower-cased with diacritics folded, å, ä and ö kept apart, at most 256
// characters.
func sortFolded(base string) string {
	base = strings.ToLower(norm.NFC.String(base))
	base = strings.NewReplacer("å", "{", "ä", "|", "ö", "}").Replace(base)
	if runes := []rune(base); len(runes) > 256 {
		base = string(runes[:256])
	}
	var b strings.Builder
	for _, r := range norm.NFD.String(base) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return norm.NFC.String(b.String())
}

// Contact is one contact as the store holds it.
type Contact struct {
	ID            ContactID      `json:"id"`
	AccountID     AccountID      `json:"accountID"`
	AddressBookID AddressBookID  `json:"addressBookID"`
	Details       ContactDetails `json:"details"`
	Photo         []byte         `json:"photo,omitempty"`
	// Conflict is the owner's version, kept when the server changed the card meanwhile (a 412).
	Conflict     *ContactDetails `json:"conflict,omitempty"`
	ChangeFailed bool            `json:"changeFailed,omitempty"`
	// PhotoFailed: the failed change is a photo the server (Graph) did not take; Try again sends
	// it once more.
	PhotoFailed bool `json:"photoFailed,omitempty"`
}

// ContactChange is what a change does to a contact.
type ContactChange string

// The changes.
const (
	ContactCreate ContactChange = "create"
	ContactUpdate ContactChange = "update"
	ContactDelete ContactChange = "delete"
)

// WithoutOrigins is the details with no entry remembering where it was read from: for a card
// other than the one they were read from, where those places mean nothing.
func (c ContactDetails) WithoutOrigins() ContactDetails {
	out := c
	out.Emails = slices.Clone(c.Emails)
	out.Phones = slices.Clone(c.Phones)
	out.Addresses = slices.Clone(c.Addresses)
	for i := range out.Emails {
		out.Emails[i].Origin = nil
	}
	for i := range out.Phones {
		out.Phones[i].Origin = nil
	}
	for i := range out.Addresses {
		out.Addresses[i].Origin = nil
	}
	return out
}

// OriginsAdopted is the details with each entry's place taken from the equal entry of card (the
// details of the card now held), in order; an entry card lacks remembers none.
func (c ContactDetails) OriginsAdopted(card ContactDetails) ContactDetails {
	out := c
	out.Emails = adoptOrigins(c.Emails, card.Emails, Labeled.Equal, func(l *Labeled) **int { return &l.Origin })
	out.Phones = adoptOrigins(c.Phones, card.Phones, Labeled.Equal, func(l *Labeled) **int { return &l.Origin })
	out.Addresses = adoptOrigins(c.Addresses, card.Addresses, PostalAddress.Equal, func(p *PostalAddress) **int { return &p.Origin })
	return out
}

func adoptOrigins[T any](list, card []T, equal func(T, T) bool, origin func(*T) **int) []T {
	out := slices.Clone(list)
	used := map[int]bool{}
	for i := range out {
		*origin(&out[i]) = nil
		for j := range card {
			if !used[j] && equal(card[j], out[i]) {
				used[j] = true
				*origin(&out[i]) = *origin(&card[j])
				break
			}
		}
	}
	return out
}
