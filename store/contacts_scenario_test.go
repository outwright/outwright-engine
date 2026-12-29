// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Contacts as the owner uses them: kept as the server holds them, sorted, searched and paged; the
// owner's edits queued and shown at once; the server's answers, conflicts and failures.
func TestContactsInUse(t *testing.T) {
	f := newContactFixture(t)

	if !t.Run("contacts follow the server, sort by family name and are searched and paged", func(t *testing.T) {
		for i := range 7 {
			family := fmt.Sprintf("Berg%d", (i*3)%7)
			if i%3 == 0 {
				family = fmt.Sprintf("Lind%d", i)
			}
			f.remote(fmt.Sprintf("/book/%d.vcf", i), personAt("P", family, fmt.Sprintf("p%d@example.org", i)), "")
		}
		f.remote("/book/a.vcf", person("X", "Åberg"), "")
		f.remote("/book/b.vcf", person("X", "abel"), "")
		f.remote("/book/0.vcf", personAt("P", "Lindgren", "p0@example.org"), "e2")
		all := f.contacts("")
		if len(all) != 9 || f.etag("/book/0.vcf") != "e2" {
			t.Fatalf("contacts %v", familyNames(all))
		}
		if names := familyNames(all); names[0] != "abel" || names[1] != "Berg1" {
			t.Fatalf("not sorted ignoring case: %v", names)
		}
		if got := f.contacts("lind"); len(got) != 3 {
			t.Fatalf("search by name: %v", familyNames(got))
		}
		if got := f.contacts("p5@example"); len(got) != 1 {
			t.Fatalf("search by address: %v", familyNames(got))
		}
		for _, text := range []string{"", "lind"} {
			want := f.contacts(text)
			var got []model.Contact
			var at ContactAt
			for range 100 {
				page, next, more, err := f.s.ContactsAfter(ctx, nil, text, at, 3)
				f.must(err)
				if len(page) > 3 {
					t.Fatalf("%q: a page of %d", text, len(page))
				}
				got = append(got, page...)
				if !more {
					break
				}
				at = next
			}
			if !slices.EqualFunc(got, want, func(a, b model.Contact) bool { return a.ID == b.ID }) {
				t.Fatalf("%q: pages give %d contacts, want %d", text, len(got), len(want))
			}
		}
		f.must(f.s.RemoveRemoteContacts(ctx, f.book.ID, []string{"/book/a.vcf", "/book/b.vcf"}))
		if len(f.contacts("")) != 7 {
			t.Fatal("contacts removed on the server stayed")
		}
	}) {
		return
	}

	if !t.Run("the owner creates, updates and deletes; each is queued and shown at once", func(t *testing.T) {
		id, err := f.s.CreateContact(ctx, personAt("Ny", "Person", "ny@example.org"), nil, f.book.ID)
		f.must(err)
		p := f.firstPending()
		if p.Change != model.ContactCreate || p.Href != "" || p.Book != f.book.ID {
			t.Fatalf("queued %+v", p)
		}
		f.done(id, "/book/ny.vcf", "e9", "v", p.Revision)
		if len(f.pendingContacts()) != 0 {
			t.Fatal("still queued")
		}
		f.must(f.s.UpdateContact(ctx, id, person("Ny", "Persson")))
		if p = f.firstPending(); p.Change != model.ContactUpdate || p.Href != "/book/ny.vcf" || p.ETag != "e9" {
			t.Fatalf("queued %+v", p)
		}
		f.must(f.s.DeleteContact(ctx, id))
		if got := f.contacts("Persson"); len(got) != 0 || !slices.Equal(f.changes(), []model.ContactChange{model.ContactDelete}) {
			t.Fatal("the delete is not queued and hidden")
		}
		f.done(id, "/book/ny.vcf", "", "", f.firstPending().Revision)
		if _, ok := f.contact(id); ok {
			t.Fatal("still held")
		}
		// A server's copy never overwrites a queued change.
		held := f.contacts("Berg")[0]
		f.must(f.s.UpdateContact(ctx, held.ID, person("Bo", "Own")))
		href := f.firstPending().Href
		if f.remote(href, person("Bo", "Server"), "e2") {
			t.Fatal("taken over a queued change")
		}
		if c, _ := f.contact(held.ID); c.Details.FamilyName != "Own" {
			t.Fatal("overwritten")
		}
	}) {
		return
	}

	if !t.Run("a conflict keeps both versions, is applied again or discarded, and a delete that meets one fails", func(t *testing.T) {
		f.remote("/1", person("Bo", "Conf"), "")
		id := f.contacts("Conf")[0].ID
		f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
		f.serverWins(id, "e7", person("Bo", "Server"))
		c, _ := f.contact(id)
		if c.Details.FamilyName != "Server" || c.Conflict == nil || c.Conflict.FamilyName != "Own" || f.hasPendingContact(id) || f.etag("/1") != "e7" {
			t.Fatalf("contact %+v", c)
		}
		f.must(f.s.ApplyContactConflictAgain(ctx, id))
		if c, _ = f.contact(id); c.Details.FamilyName != "Own" || c.Conflict != nil || f.firstPendingOf(id).ETag != "e7" {
			t.Fatalf("applied again: %+v", c)
		}
		f.serverWins(id, "e8", person("Bo", "Server"))
		f.must(f.s.DiscardContactConflict(ctx, id))
		if c, _ = f.contact(id); c.Details.FamilyName != "Server" || c.Conflict != nil || f.hasPendingContact(id) {
			t.Fatalf("discarded: %+v", c)
		}
		f.must(f.s.DeleteContact(ctx, id))
		f.serverWins(id, "e9", person("Bo", "Theirs"))
		if c, ok := f.contact(id); !ok || !c.ChangeFailed || c.Conflict != nil {
			t.Fatalf("a delete met by a conflict: %+v", c)
		}
	}) {
		return
	}

	if !t.Run("a failed change stops retrying and discarding it brings the server's version back", func(t *testing.T) {
		id, err := f.s.CreateContact(ctx, person("Fail", "Person"), nil, f.book.ID)
		f.must(err)
		f.must(f.s.ContactChangeFailed(ctx, id, f.firstPendingOf(id).Revision))
		if c, _ := f.contact(id); f.hasPendingContact(id) || !c.ChangeFailed {
			t.Fatal("not failed")
		}
		f.remote("/2", person("Bo", "Restore"), "")
		held := f.contacts("Restore")[0].ID
		f.must(f.s.UpdateContact(ctx, held, person("Bo", "Mine")))
		f.must(f.s.ContactChangeFailed(ctx, held, f.firstPendingOf(held).Revision))
		server := person("Bo", "Restore")
		f.must(f.s.RestoreContactServerVersion(ctx, held, &server, nil))
		if c, _ := f.contact(held); c.ChangeFailed || c.Details.FamilyName != "Restore" {
			t.Fatalf("restored %+v", c)
		}
	}) {
		return
	}

	t.Run("a removed book keeps the contacts with queued changes, and a Graph account's contacts go with it", func(t *testing.T) {
		f := newContactFixture(t)
		f.remote("/book/q.vcf", person("Bo", "Queued"), "")
		queued := f.contacts("Queued")[0].ID
		f.must(f.s.UpdateContact(ctx, queued, person("Bo", "Queued 2")))
		f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/other/", Name: "Other", IsReadOnly: true}}))
		books, _ := f.s.AddressBooks(ctx, f.account.ID)
		if len(books) != 1 || books[0].Href != "/other/" {
			t.Fatalf("books %+v", books)
		}
		left := f.contacts("")
		if len(left) != 1 || left[0].ID != queued || !left[0].ChangeFailed || len(f.pendingContacts()) != 0 {
			t.Fatalf("left %+v", left)
		}
		other := f.addAccount("Graph", "g@example.org", 1)
		other.CardDAV = "https://dav.example.org/"
		f.must(f.s.SaveAccount(ctx, other))
		f.must(f.s.ReplaceAddressBooks(ctx, other.ID, []BookListing{{Href: "/graph/", Name: "Graph"}}))
		graph, _ := f.s.AddressBooks(ctx, other.ID)
		_, err := f.s.UpsertRemoteContact(ctx, RemoteContact{Book: graph[0].ID, Href: "/graph/1", ETag: "e", Details: person("Cia", "Carlsson")})
		f.must(err)
		f.must(f.s.ClearContacts(ctx, f.account.ID))
		if got := f.contacts(""); len(got) != 1 || got[0].Details.FamilyName != "Carlsson" || len(f.pendingContacts()) != 0 {
			t.Fatalf("cleared: %d contacts", len(got))
		}
		if _, err = f.s.CreateContact(ctx, person("No", "Book"), nil, f.book.ID); err == nil {
			t.Fatal("a contact was made in a book that is gone")
		}
	})
}

// firstPendingOf is the contact's queued change, failing the test when it has none.
func (f *contactFixture) firstPendingOf(id model.ContactID) PendingContactChange {
	f.t.Helper()
	for _, p := range f.pendingContacts() {
		if p.Contact == id {
			return p
		}
	}
	f.t.Fatalf("nothing queued for contact %d", id)
	return PendingContactChange{}
}

// hasPendingContact is whether the contact has a queued change.
func (f *contactFixture) hasPendingContact(id model.ContactID) bool {
	f.t.Helper()
	for _, p := range f.pendingContacts() {
		if p.Contact == id {
			return true
		}
	}
	return false
}
