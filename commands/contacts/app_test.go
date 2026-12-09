// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	contactscmd "github.com/outwright/outwright-engine/commands/contacts"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// onePixel is a PNG of one pixel.
const onePixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/q842iQAAAABJRU5ErkJggg=="

func list(f *fixture, params map[string]string) []string {
	f.t.Helper()
	return names(answer[contactscmd.SearchAnswer](f, "contacts.list", params).Contacts)
}

// The Contacts tab's list: every contact of the books chosen, narrowed by text a name,
// organisation or address holds; a person card's: the contacts holding an address.
func TestTheListIsTheContactsTabs(t *testing.T) {
	f := newFixture(t)
	other := f.carddav.AddBook("Friends", false)
	f.carddav.PutCard(card("a", "Anna", "Lind", "EMAIL;TYPE=work:anna@example.org"), "a", f.book)
	f.carddav.PutCard(card("b", "Bo", "Berg", "ORG:Berg AB"), "b", f.book)
	f.carddav.PutCard(card("c", "Cia", "Ek", "EMAIL:Anna@Example.org"), "c", other)
	f.connect()
	if got := list(f, nil); !slices.Equal(got, []string{"Bo Berg", "Cia Ek", "Anna Lind"}) {
		t.Errorf("all %q", got)
	}
	for text, want := range map[string][]string{"lin": {"Anna Lind"}, "berg ab": {"Bo Berg"}, "ANNA@ex": {"Cia Ek", "Anna Lind"}} {
		if got := list(f, map[string]string{"query": text}); !slices.Equal(got, want) {
			t.Errorf("%q: %q", text, got)
		}
	}
	books := answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books
	var friends string
	for _, b := range books {
		if b.Name == "Friends" {
			friends = b.ID
		}
		if b.Via != "cardDAV" {
			t.Errorf("book %+v", b)
		}
	}
	if got := list(f, map[string]string{"books": friends}); !slices.Equal(got, []string{"Cia Ek"}) {
		t.Errorf("one book %q", got)
	}
	if got := list(f, map[string]string{"email": "ANNA@example.org"}); !slices.Equal(got, []string{"Cia Ek", "Anna Lind"}) {
		t.Errorf("by address %q", got)
	}
	if got := list(f, map[string]string{"email": "nobody@example.org"}); len(got) != 0 {
		t.Errorf("no one %q", got)
	}
}

// A long list comes in pages, each cursor taking up where the page before ended.
func TestTheListComesInPages(t *testing.T) {
	f := newFixture(t)
	for _, n := range []string{"a", "b", "c"} {
		f.carddav.PutCard(card(n, "P", strings.ToUpper(n)), n, f.book)
	}
	f.connect()
	var seen []string
	cursor := ""
	for range 5 {
		spec, resolved, err := f.registry.Resolve("contacts.list", map[string]string{"limit": "2"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := spec.Run(ctx, requestWith(resolved, cursor), nobody{})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res.Payload)
		var page contactscmd.SearchAnswer
		_ = json.Unmarshal(b, &page)
		seen = append(seen, names(page.Contacts)...)
		if cursor = res.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(seen, []string{"P A", "P B", "P C"}) {
		t.Errorf("pages %q", seen)
	}
	spec, resolved, _ := f.registry.Resolve("contacts.list", nil)
	if _, err := spec.Run(ctx, requestWith(resolved, "v1.nonsense"), nobody{}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a cursor of no one's: %v", err)
	}
}

// A contact's photo is said in its row and read on its own; one without has none.
func TestAPhotoIsReadOnItsOwn(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("a", "Anna", "Lind", "PHOTO:data:image/png;base64,"+onePixel), "a", f.book)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	anna, bo := f.idOf("Anna Lind"), f.idOf("Bo Berg")
	if row := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": anna}).Contact; !row.Photo {
		t.Errorf("Anna %+v", row)
	}
	got := answer[contactscmd.PhotoAnswer](f, "contacts.photo", map[string]string{"id": anna, "fetch": "yes"})
	if got.ID != anna || got.Data != onePixel {
		t.Errorf("photo %+v", got)
	}
	if none := answer[contactscmd.PhotoAnswer](f, "contacts.photo", map[string]string{"id": bo}); none.Data != "" {
		t.Errorf("Bo's photo %+v", none)
	}
	if _, err := f.run("contacts.photo", map[string]string{"id": "c999"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such contact: %v", err)
	}
}

func objects(t *testing.T, list []map[string]string) string {
	t.Helper()
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The editor's save: a new contact with labelled addresses, numbers, postal addresses and a photo;
// then an edit of the numbers alone, which keeps the rest, and a photo taken away.
func TestTheEditorsSaveReachesTheServer(t *testing.T) {
	f := newFixture(t)
	f.connect()
	made := answer[contactscmd.ContactAnswer](f, "contacts.save", map[string]string{
		"given_name": " Maja ", "family_name": "Ek", "title": "Chef",
		"emails":    objects(t, []map[string]string{{"label": "home", "value": "maja@example.org"}}),
		"phones":    objects(t, []map[string]string{{"label": "cell", "value": "070 1"}}),
		"addresses": objects(t, []map[string]string{{"label": "work", "street": "Storgatan 1", "locality": "Lund"}}),
		"photo":     onePixel,
	}).Contact
	if made.Name != "Maja Ek" || made.Title != "Chef" || len(made.Emails) != 1 || made.Emails[0].Label != "home" ||
		len(made.Addresses) != 1 || made.Addresses[0].Locality != "Lund" || !made.Photo || made.Version == "" {
		t.Fatalf("made %+v", made)
	}
	f.env.SendChanges(t)
	var on string
	for _, c := range f.carddav.Cards(f.book) {
		on = c
	}
	if lower := strings.ToLower(on); !strings.Contains(lower, "type=home") || !strings.Contains(on, "Storgatan 1") ||
		!strings.Contains(lower, "photo") {
		t.Errorf("on the server %q", on)
	}
	read := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": made.ID}).Contact
	edited := answer[contactscmd.ContactAnswer](f, "contacts.save", map[string]string{"id": made.ID, "version": read.Version,
		"phones": objects(t, []map[string]string{{"label": "work", "value": "08 2"}}), "remove_photo": "yes"}).Contact
	if len(edited.Phones) != 1 || edited.Phones[0].Value != "08 2" || edited.Title != "Chef" || len(edited.Emails) != 1 || edited.Photo {
		t.Fatalf("edited %+v", edited)
	}
	if _, err := f.run("contacts.save", map[string]string{"note": "nobody"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a contact with no name: %v", err)
	}
	if _, err := f.run("contacts.save", map[string]string{"id": made.ID, "emails": "[{\"value\": 7}]"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a list that is none: %v", err)
	}
	if _, err := f.run("contacts.save", map[string]string{"id": made.ID, "photo": base64.StdEncoding.EncodeToString([]byte("no picture"))}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a photo that is none: %v", err)
	}
}

// What sync changed while the editor was open stays: only what the owner changed goes over it.
func TestASaveKeepsWhatSyncChangedMeanwhile(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "TEL;TYPE=cell:070 1"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	opened := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact
	f.carddav.PutCard(card("b", "Bo", "Berg", "TEL;TYPE=cell:070 1", "NOTE:From the server"), "b", f.book)
	f.env.Sync(t)
	saved := answer[contactscmd.ContactAnswer](f, "contacts.save", map[string]string{"id": id, "version": opened.Version,
		"phones": objects(t, []map[string]string{{"label": "cell", "value": "070 9", "origin": "0"}})}).Contact
	if saved.Note != "From the server" || len(saved.Phones) != 1 || saved.Phones[0].Value != "070 9" || saved.Phones[0].Origin != nil {
		t.Errorf("saved %+v", saved)
	}
}

// A change the server did not take shows on the contact; giving it up brings the server's version
// back, and nothing waits to be sent.
func TestAFailedChangeIsGivenUp(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	pending := func() int {
		return answer[contactscmd.CountAnswer](f, "contacts.pending", map[string]string{"account": string(f.account.ID)}).Count
	}
	if _, err := f.run("contacts.save", map[string]string{"id": id, "family_name": "Own", "display_name": ""}); err != nil {
		t.Fatal(err)
	}
	if n := pending(); n != 1 {
		t.Errorf("pending %d", n)
	}
	f.carddav.FailWrites(http.StatusForbidden, 10)
	f.env.SendChanges(t)
	if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact; !got.ChangeFailed || got.Name != "Bo Own" {
		t.Fatalf("failed %+v", got)
	}
	if _, err := f.run("contacts.discard_failed", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact; got.ChangeFailed || got.Name != "Bo Berg" {
		t.Errorf("given up %+v", got)
	}
	if n := pending(); n != 0 {
		t.Errorf("pending after %d", n)
	}
	for _, name := range []string{"contacts.discard_failed", "contacts.retry_photo"} {
		if _, err := f.run(name, map[string]string{"id": "c999"}); code(err) != protocol.CodeNotFound {
			t.Errorf("%s of no contact: %v", name, err)
		}
	}
	if _, err := f.run("contacts.retry_photo", map[string]string{"id": id}); err != nil {
		t.Errorf("no photo to send again: %v", err)
	}
	if _, err := f.run("contacts.pending", map[string]string{"account": "nobody"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such account: %v", err)
	}
}

// A contact in conflict carries the owner's version beside the server's.
func TestAContactInConflictCarriesTheOwnersVersion(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	f.conflicted(id)
	got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact
	if got.Organization != "Theirs AB" || got.Conflict == nil || got.Conflict.Organization != "Mine AB" {
		t.Errorf("read %+v", got)
	}
}

func requestWith(params map[string]string, cursor string) commands.Request {
	return commands.Request{Params: params, Cursor: cursor}
}

// A search of the list that few contacts match answers once it has read a bounded number of
// contacts, with a cursor to read on, rather than reading every contact held in one call; read on
// page by page, it finds every match.
func TestContactsListBoundedRead(t *testing.T) {
	f := newFixture(t)
	f.connect()
	books, err := f.env.DAV.AddressBooks(ctx)
	if err != nil || len(books) == 0 {
		t.Fatalf("books %v %v", books, err)
	}
	book := books[0].ID
	add := func(given, family string) {
		if _, err := f.env.DAV.CreateContactWithPhoto(ctx, model.ContactDetails{GivenName: given, FamilyName: family,
			DisplayName: given + " " + family}, nil, book); err != nil {
			t.Fatal(err)
		}
	}
	add("Anna", "Aaberg")
	for i := range 2_500 {
		add("Per", fmt.Sprintf("Zeta%04d", i))
	}
	add("Anna", "Zzberg")
	var found []string
	cursor, calls := "", 0
	for {
		spec, resolved, err := f.registry.Resolve("contacts.list", map[string]string{"query": "anna", "limit": "500"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := spec.Run(ctx, requestWith(resolved, cursor), nobody{})
		if err != nil {
			t.Fatal(err)
		}
		calls++
		b, _ := json.Marshal(res.Payload)
		var page contactscmd.SearchAnswer
		_ = json.Unmarshal(b, &page)
		found = append(found, names(page.Contacts)...)
		if cursor = res.Next; cursor == "" || calls > 10 {
			break
		}
	}
	if !slices.Equal(found, []string{"Anna Aaberg", "Anna Zzberg"}) {
		t.Errorf("found %q", found)
	}
	if calls < 2 {
		t.Errorf("2,502 contacts were read in one call")
	}
}
