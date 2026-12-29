// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package contacts is the contact commands: searching and reading contacts and listing the address
// books (read), making and changing contacts (change), and deleting them (delete). Ids on the wire
// are opaque text: a contact c<n>, an address book b<n>. Only the ids are listed in a command's
// Trusted; every name, address, number, note and label is someone's text, framed by a client that
// hands an answer to a model.
package contacts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Changes is told an account's queue grew, so the change is sent (mail.Coordinator.Changed).
type Changes interface {
	Changed(model.AccountID)
}

// Deps is what the contact commands work with.
type Deps struct {
	DAV  *davsync.Service
	Mail Changes
	// Limits are the page sizes of the commands; zero is today's.
	Limits Limits
}

// Limits are the sizes of a page: contacts.search shows SearchDefault contacts and at most
// SearchMax (20 and 100), contacts.list ListDefault and at most ListMax (200 and 500, the books it
// takes too).
type Limits struct{ SearchDefault, SearchMax, ListDefault, ListMax int }

func (d Deps) changed(account model.AccountID) {
	if d.Mail != nil && account != "" {
		d.Mail.Changed(account)
	}
}

const group = "Contacts"

// The codes of a contact command's failure, beside the protocol's own.
const (
	// CodeNotEditable: a read-only address book's contact, or the book itself.
	CodeNotEditable = "not_editable"
	// CodeNoContacts: the account keeps no contacts here (CardDAV off, or none found).
	CodeNoContacts = "no_contacts"
	// CodeUnreadable: the contact's copy cannot be read, so it is not changed.
	CodeUnreadable = "unreadable"
	// CodeNoConflict: the contact holds no conflict to resolve.
	CodeNoConflict = "no_conflict"
)

// failure is a service's error as the command's answer; no contact's text is in it.
func failure(err error) error {
	switch {
	case errors.Is(err, davsync.ErrNotFound):
		return commands.Fail(protocol.CodeNotFound, "There is no such contact or address book.")
	case errors.Is(err, davsync.ErrNotEditable):
		return commands.Fail(CodeNotEditable, "That address book is read-only.")
	case errors.Is(err, davsync.ErrNoService):
		return commands.Fail(CodeNoContacts, "That account has no contacts here.")
	case errors.Is(err, davsync.ErrUnreadable):
		return commands.Fail(CodeUnreadable, "The server's copy of the contact can't be read, so it is left as it is.")
	case errors.Is(err, davsync.ErrNoConflict):
		return commands.Fail(CodeNoConflict, "The contact has no conflict to settle.")
	}
	return err
}

// Labeled is an address or a number with its label (work, home…), both someone's text.
type Labeled struct {
	Label string `json:"label,omitempty"`
	Value string `json:"value"`
	// Origin is where a full contact's entry was read from in the server's card (contacts.get), so
	// an edit sent back with it (contacts.save) goes to that entry; ours, not someone's text.
	Origin *int `json:"origin,omitempty"`
}

// Address is a postal address.
type Address struct {
	Label      string `json:"label,omitempty"`
	Street     string `json:"street,omitempty"`
	Locality   string `json:"locality,omitempty"`
	Region     string `json:"region,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country,omitempty"`
	// Origin is as Labeled's.
	Origin *int `json:"origin,omitempty"`
}

// Contact is one contact. Name is how it is shown: its display name, else its given and family
// names, else its organisation, else its first address.
type Contact struct {
	ID           string    `json:"id"`
	Account      string    `json:"account"`
	Book         string    `json:"book"`
	Name         string    `json:"name"`
	GivenName    string    `json:"given_name,omitempty"`
	FamilyName   string    `json:"family_name,omitempty"`
	DisplayName  string    `json:"display_name,omitempty"`
	Organization string    `json:"organization,omitempty"`
	Title        string    `json:"title,omitempty"`
	Note         string    `json:"note,omitempty"`
	Emails       []Labeled `json:"emails"`
	Phones       []Labeled `json:"phones"`
	Addresses    []Address `json:"addresses,omitempty"`
	// Photo is whether the contact has a photo (contacts.photo reads it).
	Photo bool `json:"photo,omitempty"`
	// From contacts.get: ChangeFailed is a change of the owner's the server did not take,
	// PhotoFailed that it was a photo (contacts.retry_photo sends it again), Conflict the owner's
	// version held beside the server's newer one, and Version what the details were read as, which
	// contacts.save is given back.
	ChangeFailed bool     `json:"change_failed,omitempty"`
	PhotoFailed  bool     `json:"photo_failed,omitempty"`
	Conflict     *Contact `json:"conflict,omitempty"`
	Version      string   `json:"version,omitempty"`
}

// SearchAnswer is contacts.search's answer.
type SearchAnswer struct {
	Contacts []Contact `json:"contacts"`
}

// ContactAnswer is the answer of contacts.get, contacts.create and contacts.update.
type ContactAnswer struct {
	Contact Contact `json:"contact"`
}

// Book is one address book of contacts.books. Name is the server's.
type Book struct {
	ID       string `json:"id"`
	Account  string `json:"account"`
	Name     string `json:"name"`
	ReadOnly bool   `json:"read_only,omitempty"`
	// Via is the protocol its account's contacts come over: cardDAV or graph.
	Via string `json:"via,omitempty"`
}

// BooksAnswer is contacts.books' answer.
type BooksAnswer struct {
	Books []Book `json:"books"`
}

// Conflict is a contact whose owner's edit met a newer card on the server: Server is the contact
// as the server holds it now, Mine the owner's version.
type Conflict struct {
	ID      string  `json:"id"`
	Account string  `json:"account"`
	Book    string  `json:"book"`
	Server  Contact `json:"server"`
	Mine    Contact `json:"mine"`
}

// ConflictsAnswer is contacts.conflicts' answer.
type ConflictsAnswer struct {
	Conflicts []Conflict `json:"conflicts"`
}

// DeleteAnswer is contacts.delete's answer.
type DeleteAnswer struct {
	ID string `json:"id"`
}

// contactTrusted are the fields of a contact that are ours.
var contactTrusted = []string{"id", "account", "book", "photo", "change_failed", "photo_failed", "version", "origin"}

// maxListed is the most addresses, numbers or postal addresses of one contact an answer carries.
const maxListed = 50

func labeled(list []model.Labeled, origins bool) []Labeled {
	out := make([]Labeled, 0, min(len(list), maxListed))
	for _, l := range list[:min(len(list), maxListed)] {
		entry := Labeled{Label: l.Label, Value: l.Value}
		if origins {
			entry.Origin = l.Origin
		}
		out = append(out, entry)
	}
	return out
}

// row is a contact as an answer carries it; full adds its title, note and postal addresses, where
// each entry was read from, what the editor shows of a change not taken, and its version.
func row(c model.Contact, full bool) Contact {
	out := fields(c.Details, full)
	out.ID, out.Account, out.Book, out.Photo = c.ID.Wire(), string(c.AccountID), c.AddressBookID.Wire(), len(c.Photo) > 0
	if !full {
		return out
	}
	out.ChangeFailed, out.PhotoFailed, out.Version = c.ChangeFailed, c.PhotoFailed, version(c.Details)
	if c.Conflict != nil {
		mine := fields(*c.Conflict, true)
		out.Conflict = &mine
	}
	return out
}

// fields is what a contact's details show; full adds its title, note, postal addresses and where
// each entry was read from.
func fields(d model.ContactDetails, full bool) Contact {
	out := Contact{Name: d.Name(), GivenName: d.GivenName, FamilyName: d.FamilyName, DisplayName: d.DisplayName,
		Organization: d.Organization, Emails: labeled(d.Emails, full), Phones: labeled(d.Phones, full)}
	if !full {
		return out
	}
	out.Title, out.Note = d.Title, d.Note
	for _, a := range d.Addresses[:min(len(d.Addresses), maxListed)] {
		out.Addresses = append(out.Addresses, Address{Label: a.Label, Street: a.Street, Locality: a.Locality, Region: a.Region,
			PostalCode: a.PostalCode, Country: a.Country, Origin: a.Origin})
	}
	return out
}

// version names the details as they are held now: a save given another one was edited from details
// sync has changed since.
func version(d model.ContactDetails) string {
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// contactID is a contact's wire id; text that is none does not resolve.
func contactID(text string) (model.ContactID, error) {
	id, err := model.ParseContactID(text)
	if err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a contact's id.", text)
	}
	return id, nil
}

// count is "1 contact", "3 contacts".
func count(n int, what string) string {
	if n == 1 {
		return "1 " + what + "."
	}
	return strconv.Itoa(n) + " " + what + "s."
}

// limits are the page sizes with today's for each one left zero.
func (d Deps) limits() Limits {
	l := d.Limits
	for _, v := range []struct {
		to *int
		is int
	}{{&l.SearchDefault, defaultLimit}, {&l.SearchMax, maxLimit}, {&l.ListDefault, defaultListed}, {&l.ListMax, maxListedPage}} {
		if *v.to <= 0 {
			*v.to = v.is
		}
	}
	return l
}
