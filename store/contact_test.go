// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func person(given, family string) model.ContactDetails {
	return model.ContactDetails{GivenName: given, FamilyName: family}
}

func personAt(given, family, email string) model.ContactDetails {
	d := person(given, family)
	d.Emails = []model.Labeled{{Label: "work", Value: email}}
	return d
}

// contactFixture is a store with one CardDAV account and its address book.
type contactFixture struct {
	*fixture
	book model.AddressBook
}

func newContactFixture(t *testing.T) *contactFixture {
	t.Helper()
	f := newFixture(t)
	f.account.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Contacts"}}))
	books, err := f.s.AddressBooks(ctx, f.account.ID)
	f.must(err)
	return &contactFixture{fixture: f, book: books[0]}
}

func (f *contactFixture) remote(href string, d model.ContactDetails, etag string) bool {
	f.t.Helper()
	if etag == "" {
		etag = "e1"
	}
	kept, err := f.s.UpsertRemoteContact(ctx, RemoteContact{Book: f.book.ID, Href: href, ETag: etag, VCard: []byte("BEGIN:VCARD"), Details: d})
	f.must(err)
	return kept
}

func (f *contactFixture) contacts(text string) []model.Contact {
	f.t.Helper()
	all, err := f.s.Contacts(ctx, nil, text)
	f.must(err)
	return all
}

func (f *contactFixture) contact(id model.ContactID) (model.Contact, bool) {
	f.t.Helper()
	c, ok, err := f.s.Contact(ctx, id)
	f.must(err)
	return c, ok
}

func (f *contactFixture) pendingContacts() []PendingContactChange {
	f.t.Helper()
	p, err := f.s.PendingContactChanges(ctx, f.account.ID)
	f.must(err)
	return p
}

func (f *contactFixture) firstPending() PendingContactChange {
	f.t.Helper()
	p := f.pendingContacts()
	if len(p) == 0 {
		f.t.Fatal("nothing queued")
	}
	return p[0]
}

func (f *contactFixture) changes() []model.ContactChange {
	var out []model.ContactChange
	for _, p := range f.pendingContacts() {
		out = append(out, p.Change)
	}
	return out
}

func (f *contactFixture) etag(href string) string {
	f.t.Helper()
	tags, err := f.s.RemoteContactETags(ctx, f.book.ID)
	f.must(err)
	return tags[href]
}

func (f *contactFixture) done(id model.ContactID, href, etag, card string, revision int) {
	f.t.Helper()
	f.must(f.s.ContactChangeDone(ctx, id, ContactDone{Href: href, ETag: etag, VCard: []byte(card), Revision: revision}))
}

func (f *contactFixture) serverWins(id model.ContactID, etag string, d model.ContactDetails) {
	f.t.Helper()
	f.must(f.s.ContactChangeConflicted(ctx, id, ServerContact{ETag: etag, VCard: []byte("s"), Details: d}))
}

func familyNames(cs []model.Contact) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Details.FamilyName)
	}
	return out
}
