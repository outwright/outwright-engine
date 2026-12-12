// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"database/sql"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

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

func TestAnAccountKeepsItsCardDAVFieldsAcrossASave(t *testing.T) {
	f := newFixture(t)
	a := f.account
	a.CardDAV, a.CardDAVUnconfirmed, a.SavesContactsToPhone = "https://dav.example.org/", "https://other.example.net/", true
	f.must(f.s.SaveAccount(ctx, a))
	read, err := f.s.Account(ctx, a.ID)
	f.must(err)
	if read.CardDAV != a.CardDAV || read.CardDAVUnconfirmed != a.CardDAVUnconfirmed || !read.SavesContactsToPhone {
		t.Fatalf("read %+v", read)
	}
}

func TestContactsFollowTheServer(t *testing.T) {
	f := newContactFixture(t)
	if !f.remote("/book/a.vcf", personAt("Bo", "Berg", "Bo@Example.org"), "") || !f.remote("/book/b.vcf", person("Cia", "Carlsson"), "") {
		t.Fatal("not kept")
	}
	f.remote("/book/a.vcf", person("Bo", "Bergman"), "e2")
	all := f.contacts("")
	if len(all) != 2 || all[0].Details.FamilyName != "Bergman" || f.etag("/book/a.vcf") != "e2" {
		t.Fatalf("contacts %v", familyNames(all))
	}
	f.must(f.s.RemoveRemoteContacts(ctx, f.book.ID, []string{"/book/a.vcf"}))
	in, err := f.s.Contacts(ctx, []model.AddressBookID{f.book.ID}, "")
	f.must(err)
	if !slices.Equal(familyNames(in), []string{"Carlsson"}) {
		t.Fatalf("left %v", familyNames(in))
	}
	f.must(f.s.SetAddressBookSyncToken(ctx, f.book.ID, "tok"))
	if tok, _ := f.s.AddressBookSyncToken(ctx, f.book.ID); tok != "tok" {
		t.Fatal("token lost")
	}
	f.must(f.s.SetAddressBookSyncToken(ctx, f.book.ID, ""))
	if tok, _ := f.s.AddressBookSyncToken(ctx, f.book.ID); tok != "" {
		t.Fatal("token kept")
	}
}

func TestContactsSortByFamilyNameIgnoringCaseAndAccents(t *testing.T) {
	f := newContactFixture(t)
	for i, family := range []string{"Åberg", "abel", "Öst", "Zorn", "Éklund", "Ek"} {
		f.remote(string(rune('1'+i)), person("X", family), "")
	}
	if got := familyNames(f.contacts("")); !slices.Equal(got, []string{"abel", "Ek", "Éklund", "Zorn", "Åberg", "Öst"}) {
		t.Fatalf("order %v", got)
	}
}

func TestTheListMatchesNameOrganisationAndAddress(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", personAt("Anna", "Lind", "anna@example.org"), "")
	bo := person("Bo", "Berg")
	bo.Organization = "Acme Verkstad"
	f.remote("/2", bo, "")
	f.remote("/3", personAt("Cia", "Ek", "cia@Work.example.org"), "")
	given := func(text string) []string {
		var out []string
		for _, c := range f.contacts(text) {
			out = append(out, c.Details.GivenName)
		}
		return out
	}
	for text, want := range map[string][]string{"lind": {"Anna"}, "verkstad": {"Bo"}, "WORK.example": {"Cia"}, "zzz": nil} {
		if got := given(text); !slices.Equal(got, want) {
			t.Fatalf("%q: %v", text, got)
		}
	}
	if len(given("")) != 3 {
		t.Fatal("not all")
	}
}

func TestAnOwnersContactEditIsQueued(t *testing.T) {
	f := newContactFixture(t)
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
	p = f.firstPending()
	if p.Change != model.ContactUpdate || p.Href != "/book/ny.vcf" || p.ETag != "e9" || string(p.VCard) != "v" {
		t.Fatalf("queued %+v", p)
	}
	f.must(f.s.DeleteContact(ctx, id))
	if len(f.contacts("")) != 0 || !slices.Equal(f.changes(), []model.ContactChange{model.ContactDelete}) {
		t.Fatal("the delete is not queued and hidden")
	}
	f.done(id, "/book/ny.vcf", "", "", f.firstPending().Revision)
	if _, ok := f.contact(id); ok {
		t.Fatal("still held")
	}
}

func TestAQueuedContactIsNotOverwrittenByTheServer(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	if f.remote("/1", person("Bo", "Server"), "e2") {
		t.Fatal("taken over a queued change")
	}
	if c, _ := f.contact(id); c.Details.FamilyName != "Own" {
		t.Fatal("overwritten")
	}
	f.must(f.s.RemoveRemoteContacts(ctx, f.book.ID, []string{"/1"}))
	if _, ok := f.contact(id); !ok {
		t.Fatal("removed")
	}
}

// conflicted is a contact whose owner's edit met the server's newer card.
func conflictedContact(t *testing.T) (*contactFixture, model.ContactID) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	f.serverWins(id, "e7", person("Bo", "Server"))
	return f, id
}

// sentContact is a held contact with an edit queued.
func sentContact(f *contactFixture) model.ContactID {
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "First")))
	return id
}

func TestAFreshEditSettlesAHeldConflict(t *testing.T) {
	f, id := conflictedContact(t)
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "New")))
	c, _ := f.contact(id)
	if c.Conflict != nil || c.ChangeFailed || !slices.Equal(f.changes(), []model.ContactChange{model.ContactUpdate}) {
		t.Fatalf("contact %+v", c)
	}
}

func TestAReadOnlyBookRefusesTheOwnersEdits(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Contacts", IsReadOnly: true}}))
	expectError(t, f.s.UpdateContact(ctx, id, person("Bo", "X")), ErrReadOnlyAddressBook)
	expectError(t, f.s.DeleteContact(ctx, id), ErrReadOnlyAddressBook)
	_, err := f.s.CreateContact(ctx, person("Ny", "X"), nil, f.book.ID)
	expectError(t, err, ErrReadOnlyAddressBook)
	if len(f.pendingContacts()) != 0 || len(f.contacts("")) != 1 {
		t.Fatal("changed")
	}
}

func TestAContactConflictKeepsBothVersions(t *testing.T) {
	f, id := conflictedContact(t)
	c, _ := f.contact(id)
	if c.Details.FamilyName != "Server" || c.Conflict == nil || c.Conflict.FamilyName != "Own" || len(f.pendingContacts()) != 0 || f.etag("/1") != "e7" {
		t.Fatalf("contact %+v", c)
	}
}

func TestApplyingAContactConflictAgainQueuesAnUpdate(t *testing.T) {
	f, id := conflictedContact(t)
	f.must(f.s.ApplyContactConflictAgain(ctx, id))
	c, _ := f.contact(id)
	p := f.firstPending()
	if c.Details.FamilyName != "Own" || c.Conflict != nil || p.Change != model.ContactUpdate || p.ETag != "e7" {
		t.Fatalf("contact %+v queued %+v", c, p)
	}
}

func TestDiscardingAContactConflictDropsTheOwnersVersion(t *testing.T) {
	f, id := conflictedContact(t)
	f.must(f.s.DiscardContactConflict(ctx, id))
	if c, _ := f.contact(id); c.Details.FamilyName != "Server" || c.Conflict != nil || len(f.pendingContacts()) != 0 {
		t.Fatalf("contact %+v", c)
	}
}

func TestAFailedContactChangeStopsRetrying(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	if c, _ := f.contact(id); len(f.pendingContacts()) != 0 || !c.ChangeFailed {
		t.Fatal("not failed")
	}
}

func TestAFailedContactChangeStartsTheCountAgain(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	rev := f.firstPending().Revision
	for range 3 {
		_, err := f.s.ContactChangeAttempted(ctx, id, rev, time.Unix(0, 0), 10*time.Minute)
		f.must(err)
	}
	f.must(f.s.ContactChangeFailed(ctx, id, rev))
	if n, _ := f.s.ContactChangeAttempted(ctx, id, rev, time.Unix(0, 0), 10*time.Minute); n != 1 {
		t.Fatalf("attempts %d", n)
	}
}

func TestApplyingAgainSendsAGivenUpPhotoAgain(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	mine := []byte{1, 2, 3}
	f.must(f.s.UpdateContactAndPhoto(ctx, id, person("Bo", "Own"), mine))
	f.must(f.s.PhotoGivenUp(ctx, id, f.firstPending().Revision))
	f.serverWins(id, "e7", person("Bo", "Server"))
	f.must(f.s.ApplyContactConflictAgain(ctx, id))
	if c, _ := f.contact(id); c.PhotoFailed {
		t.Fatal("still a failed photo")
	}
	f.must(f.s.SetServerPhoto(ctx, id, []byte{9}))
	if c, _ := f.contact(id); !slices.Equal(c.Photo, mine) {
		t.Fatal("the server's photo replaced the owner's")
	}
}

func TestAFailedDeleteIsNoPhotoFailure(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	f.must(f.s.PhotoGivenUp(ctx, id, f.firstPending().Revision))
	f.must(f.s.DeleteContact(ctx, id))
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	if c, _ := f.contact(id); !c.ChangeFailed || c.PhotoFailed {
		t.Fatalf("contact %+v", c)
	}
}

func TestARemovedBookKeepsTheContactsWithQueuedChanges(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/a.vcf", person("Bo", "Berg"), "")
	f.remote("/book/b.vcf", person("Cia", "Carlsson"), "")
	queued := f.contacts("Berg")[0].ID
	f.must(f.s.UpdateContact(ctx, queued, person("Bo", "Own")))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/other/", Name: "Other", IsReadOnly: true}}))
	books, _ := f.s.AddressBooks(ctx, f.account.ID)
	if len(books) != 1 || books[0].Href != "/other/" || !books[0].IsReadOnly {
		t.Fatalf("books %+v", books)
	}
	left := f.contacts("")
	if len(left) != 1 || left[0].ID != queued || !left[0].ChangeFailed || len(f.pendingContacts()) != 0 {
		t.Fatalf("left %+v", left)
	}
}

func TestARemovedBookDropsContactsWithAQueuedDelete(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/a.vcf", person("Bo", "Berg"), "")
	gone := f.contacts("Berg")[0].ID
	f.must(f.s.DeleteContact(ctx, gone))
	unsent, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.DeleteContact(ctx, unsent))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, nil))
	_, ok1 := f.contact(gone)
	_, ok2 := f.contact(unsent)
	if ok1 || ok2 || len(f.contacts("")) != 0 {
		t.Fatal("deleted contacts stayed")
	}
}

func TestKnownSendersTakeTheContacts(t *testing.T) {
	f := newContactFixture(t)
	f.upsert(f.sent.ID, msg{uid: 1, to: []string{"Sent@Example.org"}})
	f.remote("/1", personAt("Bo", "Berg", "Bo@Example.org"), "")
	if emails, _ := f.s.ContactEmails(ctx, f.account.ID); !maps.Equal(emails, map[string]bool{"bo@example.org": true}) {
		t.Fatalf("emails %v", emails)
	}
	if known, _ := f.s.KnownSenders(ctx, f.account.ID); !maps.Equal(known, map[string]bool{"sent@example.org": true, "bo@example.org": true}) {
		t.Fatalf("known %v", known)
	}
	if found, _ := f.s.ContactsWithEmail(ctx, "BO@example.org"); len(found) != 1 {
		t.Fatal("not found by address")
	}
}

func TestAContactsMailMovesToFocusedUnlessSortedByHand(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", personAt("Bo", "Berg", "bo@example.org"), "")
	f.remote("/2", personAt("Cia", "Ek", "cia@example.org"), "")
	f.upsert(f.inbox.ID, msg{uid: 1, from: "Bo@example.org", class: model.InboxOther},
		msg{uid: 2, from: "cia@example.org", class: model.InboxOther}, msg{uid: 3, from: "zed@example.org", class: model.InboxOther})
	f.must(f.s.SetOverride(ctx, "cia@example.org", model.InboxOther))
	if n, err := f.s.FocusContactsMail(ctx, f.account.ID); err != nil || n != 1 {
		t.Fatalf("moved %d %v", n, err)
	}
	classes := map[uint32]model.InboxClass{}
	for _, uid := range []uint32{1, 2, 3} {
		id := f.folderIndex(f.inbox.ID)[uid]
		m, _ := f.message(id)
		classes[uid] = m.InboxClass
	}
	if classes[1] != model.InboxFocused || classes[2] != model.InboxOther || classes[3] != model.InboxOther {
		t.Fatalf("classes %v", classes)
	}
}

func TestTheOwnersVersionOfAConflictForgetsWhereItsEntriesCameFrom(t *testing.T) {
	f := newContactFixture(t)
	bo := person("Bo", "Berg")
	bo.Emails = []model.Labeled{{Label: "work", Value: "a@example.org", Origin: ptr(0)}}
	f.remote("/1", bo, "")
	id := f.contacts("")[0].ID
	own := bo
	own.Emails = []model.Labeled{{Label: "work", Value: "a2@example.org", Origin: ptr(0)}}
	f.must(f.s.UpdateContact(ctx, id, own))
	f.serverWins(id, "e7", person("Bo", "Server"))
	if c, _ := f.contact(id); c.Conflict.Emails[0].Origin != nil {
		t.Fatal("the conflict remembers a place")
	}
	f.must(f.s.ApplyContactConflictAgain(ctx, id))
	if c, _ := f.contact(id); c.Details.Emails[0].Origin != nil {
		t.Fatal("the applied version remembers a place")
	}
}

func TestAnEditMadeDuringASendForgetsWhereItsEntriesCameFrom(t *testing.T) {
	f := newContactFixture(t)
	bo := person("Bo", "Berg")
	bo.Emails = []model.Labeled{{Label: "work", Value: "a@example.org", Origin: ptr(0)}}
	f.remote("/1", bo, "")
	id := f.contacts("")[0].ID
	first := bo
	first.FamilyName = "First"
	f.must(f.s.UpdateContact(ctx, id, first))
	rev := f.firstPending().Revision
	second := first
	second.Emails = []model.Labeled{{Label: "work", Value: "a2@example.org", Origin: ptr(0)}}
	f.must(f.s.UpdateContact(ctx, id, second))
	f.done(id, "/1", "e5", "n", rev)
	if c, _ := f.contact(id); c.Details.Emails[0].Origin != nil {
		t.Fatal("the edit remembers a place in a card it was not counted in")
	}
}

func TestADoneSendAdoptsThePlacesOfTheCardSent(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, personAt("Ny", "Person", "ny@example.org"), nil, f.book.ID)
	f.must(err)
	card := personAt("Ny", "Person", "ny@example.org")
	card.Emails[0].Origin = ptr(2)
	f.must(f.s.ContactChangeDone(ctx, id, ContactDone{Href: "/n", ETag: "e", VCard: []byte("v"), Revision: f.firstPending().Revision, Card: &card}))
	if c, _ := f.contact(id); c.Details.Emails[0].Origin == nil || *c.Details.Emails[0].Origin != 2 {
		t.Fatalf("places %+v", c.Details.Emails)
	}
}

func TestAContactConflictSurvivesTheBooksRemovalAndTheServersDelete(t *testing.T) {
	f, id := conflictedContact(t)
	f.must(f.s.RemoveRemoteContacts(ctx, f.book.ID, []string{"/1"}))
	if c, _ := f.contact(id); c.Conflict == nil || c.Conflict.FamilyName != "Own" {
		t.Fatal("lost on the server's delete")
	}
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/x/", Name: "X"}}))
	if c, _ := f.contact(id); c.Conflict == nil || c.Conflict.FamilyName != "Own" {
		t.Fatal("lost with the book")
	}
}

func TestAServerUpdateRefreshesTheCopyButKeepsTheConflict(t *testing.T) {
	f, id := conflictedContact(t)
	if !f.remote("/1", person("Bo", "Newer"), "e8") {
		t.Fatal("not taken")
	}
	c, _ := f.contact(id)
	if c.Details.FamilyName != "Newer" || c.Conflict.FamilyName != "Own" || f.etag("/1") != "e8" {
		t.Fatalf("contact %+v", c)
	}
}

func TestAFailedEditSurvivesTheServerAndTheBooksRemoval(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	if f.remote("/1", person("Bo", "Server"), "e2") {
		t.Fatal("taken over a failed change")
	}
	f.must(f.s.RemoveRemoteContacts(ctx, f.book.ID, []string{"/1"}))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/x/", Name: "X"}}))
	if c, ok := f.contact(id); !ok || c.Details.FamilyName != "First" || !c.ChangeFailed {
		t.Fatalf("contact %+v", c)
	}
}

func TestAContactEditDuringASendKeepsTheNewerChange(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	rev := f.firstPending().Revision
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Second")))
	f.done(id, "/1", "e5", "n", rev)
	p := f.firstPending()
	if c, _ := f.contact(id); p.Change != model.ContactUpdate || p.ETag != "e5" || string(p.VCard) != "n" || c.Details.FamilyName != "Second" {
		t.Fatalf("queued %+v", p)
	}
}

func TestADeleteDuringASendStaysADelete(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	rev := f.firstPending().Revision
	f.must(f.s.DeleteContact(ctx, id))
	f.done(id, "/1", "e5", "n", rev)
	if p := f.firstPending(); p.Change != model.ContactDelete || p.ETag != "e5" {
		t.Fatalf("queued %+v", p)
	}
}

func TestAContactConflictDuringANewerEditHoldsTheEdit(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Second")))
	f.serverWins(id, "e6", person("Bo", "Server"))
	c, _ := f.contact(id)
	if c.Details.FamilyName != "Server" || c.Conflict.FamilyName != "Second" || len(f.pendingContacts()) != 0 || f.etag("/1") != "e6" {
		t.Fatalf("contact %+v", c)
	}
	f.must(f.s.ApplyContactConflictAgain(ctx, id))
	if c, _ := f.contact(id); f.firstPending().ETag != "e6" || c.Details.FamilyName != "Second" {
		t.Fatal("not applied again")
	}
}

func TestAContactConflictDuringANewerDeleteIsAFailedChange(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	f.must(f.s.DeleteContact(ctx, id))
	f.serverWins(id, "e6", person("Bo", "Server"))
	c, _ := f.contact(id)
	if c.Details.FamilyName != "Server" || c.Conflict != nil || !c.ChangeFailed || len(f.pendingContacts()) != 0 || len(f.contacts("")) != 1 {
		t.Fatalf("contact %+v", c)
	}
	f.must(f.s.DeleteContact(ctx, id))
	if p := f.firstPending(); p.Change != model.ContactDelete || p.ETag != "e6" {
		t.Fatalf("queued %+v", p)
	}
	if c, _ := f.contact(id); c.ChangeFailed {
		t.Fatal("still failed")
	}
}

func TestAContactDeleteThatMeetsAConflictIsAFailedChangeUntilDiscarded(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.DeleteContact(ctx, id))
	f.serverWins(id, "e6", person("Bo", "Server"))
	if c, _ := f.contact(id); !c.ChangeFailed || c.Conflict != nil || c.Details.FamilyName != "Server" {
		t.Fatalf("contact %+v", c)
	}
	server := person("Bo", "Server")
	f.must(f.s.RestoreContactServerVersion(ctx, id, &server, nil))
	if c, _ := f.contact(id); c.ChangeFailed || c.Details.FamilyName != "Server" || len(f.pendingContacts()) != 0 {
		t.Fatalf("contact %+v", c)
	}
}

func TestAStaleContactFailureLeavesTheNewerEditQueued(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	rev := f.firstPending().Revision
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Second")))
	f.must(f.s.ContactChangeFailed(ctx, id, rev))
	p := f.pendingContacts()
	if c, _ := f.contact(id); len(p) != 1 || p[0].Revision == rev || c.ChangeFailed || c.Details.FamilyName != "Second" {
		t.Fatalf("queued %+v", p)
	}
}

func TestAContactConflictAfterADiscardDuringTheSendShowsTheServersCard(t *testing.T) {
	f := newContactFixture(t)
	id := sentContact(f)
	berg := person("Bo", "Berg")
	f.must(f.s.RestoreContactServerVersion(ctx, id, &berg, nil))
	f.serverWins(id, "e6", person("Bo", "Server"))
	if c, _ := f.contact(id); c.Details.FamilyName != "Server" || c.Conflict != nil || len(f.pendingContacts()) != 0 || f.etag("/1") != "e6" {
		t.Fatalf("contact %+v", c)
	}
}

func TestAnEditedCreateStaysACreateWithoutAnAddress(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	for _, family := range []string{"Persson", "Pers"} {
		f.must(f.s.UpdateContact(ctx, id, person("Ny", family)))
		if !slices.Equal(f.changes(), []model.ContactChange{model.ContactCreate}) {
			t.Fatalf("changes %v", f.changes())
		}
	}
}

func TestApplyingAgainKeepsANewerEditAndClearsTheFailure(t *testing.T) {
	f, id := conflictedContact(t)
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Newest")))
	f.must(f.s.ApplyContactConflictAgain(ctx, id))
	c, _ := f.contact(id)
	if c.Details.FamilyName != "Newest" || c.Conflict != nil || c.ChangeFailed || !slices.Equal(f.changes(), []model.ContactChange{model.ContactUpdate}) {
		t.Fatalf("contact %+v", c)
	}
}

func TestADeletedUnsentCreateIsAQueuedDelete(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, personAt("Ny", "Person", "ny@example.org"), nil, f.book.ID)
	f.must(err)
	sent := f.firstPending()
	f.must(f.s.DeleteContact(ctx, id))
	if emails, _ := f.s.ContactEmails(ctx, f.account.ID); len(f.contacts("")) != 0 || len(emails) != 0 {
		t.Fatal("still shown")
	}
	p := f.firstPending()
	if p.Change != model.ContactDelete || p.Href != "" || p.Revision <= sent.Revision {
		t.Fatalf("queued %+v", p)
	}
	// The create's PUT was answered after the delete: its address is kept, so the delete is sent.
	f.done(id, "/book/ny.vcf", "e1", "v", sent.Revision)
	if p := f.firstPending(); p.Change != model.ContactDelete || p.Href != "/book/ny.vcf" {
		t.Fatalf("queued %+v", p)
	}
}

func TestAContactsCreateTargetIsKeptUntilDone(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.SetContactCreateTarget(ctx, id, "/book/ny.vcf", []byte("v")))
	if href, _, ok, _ := f.s.ContactCreateTarget(ctx, id); !ok || href != "/book/ny.vcf" {
		t.Fatal("no target")
	}
	f.done(id, "/book/ny.vcf", "e1", "v", f.firstPending().Revision)
	if _, _, ok, _ := f.s.ContactCreateTarget(ctx, id); ok {
		t.Fatal("the target stayed")
	}
}

func TestFocusLeavesOutAContactWithAQueuedDelete(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", personAt("Bo", "Berg", "bo@example.org"), "")
	f.upsert(f.inbox.ID, msg{uid: 1, from: "bo@example.org", class: model.InboxOther})
	f.must(f.s.DeleteContact(ctx, f.contacts("")[0].ID))
	if n, _ := f.s.FocusContactsMail(ctx, f.account.ID); n != 0 {
		t.Fatalf("moved %d", n)
	}
}

func TestStoredContactNonsenseIsReadAsEmpty(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		b := make([]byte, r.IntN(200))
		for i := range b {
			b[i] = byte(r.UintN(256))
		}
		decoded[model.ContactDetails](nullString(string(b)))
	}
	older, ok := decoded[model.ContactDetails](nullString(`{"givenName":"Bo"}`))
	if !ok || older.GivenName != "Bo" || len(older.Emails) != 0 {
		t.Fatalf("older %+v", older)
	}
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	_, err := f.s.db.ExecContext(ctx, `UPDATE contact SET details_json = 'not json', conflict_json = '{'`)
	f.must(err)
	if len(f.contacts("")) != 1 {
		t.Fatal("an unreadable contact is not listed")
	}
}

func TestARestoredContactEndsAFailedChange(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/b.vcf", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	if card, _ := f.s.ServerCard(ctx, id); string(card) != "BEGIN:VCARD" {
		t.Fatalf("card %q", card)
	}
	berg := person("Bo", "Berg")
	f.must(f.s.RestoreContactServerVersion(ctx, id, &berg, nil))
	if c, _ := f.contact(id); c.ChangeFailed || c.Details.FamilyName != "Berg" || len(f.pendingContacts()) != 0 {
		t.Fatalf("contact %+v", c)
	}
	if !f.remote("/book/b.vcf", person("Bo", "Server"), "e2") {
		t.Fatal("the server's next version is not taken")
	}
	if c, _ := f.contact(id); c.Details.FamilyName != "Server" {
		t.Fatal("not shown")
	}
}

func TestRestoringAContactTheServerNeverHadRemovesIt(t *testing.T) {
	f := newContactFixture(t)
	id, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	if card, _ := f.s.ServerCard(ctx, id); card != nil {
		t.Fatal("a server card")
	}
	f.must(f.s.RestoreContactServerVersion(ctx, id, nil, nil))
	if _, ok := f.contact(id); ok {
		t.Fatal("still held")
	}
}

func TestRestoringAnUnreadableCardFetchesItAgain(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	f.must(f.s.ContactChangeFailed(ctx, id, f.firstPending().Revision))
	f.must(f.s.SetAddressBookSyncToken(ctx, f.book.ID, "t"))
	f.must(f.s.RestoreContactServerVersion(ctx, id, nil, nil))
	if c, _ := f.contact(id); c.ChangeFailed {
		t.Fatal("still failed")
	}
	if tok, _ := f.s.AddressBookSyncToken(ctx, f.book.ID); tok != "" || f.etag("/1") != "" {
		t.Fatal("the server's state stayed")
	}
}

func TestUnreadableDetailsCannotBeEditedUntilRepaired(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	_, err := f.s.db.ExecContext(ctx, `UPDATE contact SET details_json = 'not json'`)
	f.must(err)
	expectError(t, f.s.UpdateContact(ctx, id, person("Bo", "Own")), ErrUnreadableContact)
	if u, _ := f.s.UnreadableContacts(ctx, f.account.ID); len(u) != 1 || u[0].Contact != id || string(u[0].VCard) != "BEGIN:VCARD" {
		t.Fatalf("unreadable %+v", u)
	}
	f.must(f.s.RepairContactDetails(ctx, id, person("Bo", "Berg"), nil))
	if u, _ := f.s.UnreadableContacts(ctx, f.account.ID); len(u) != 0 {
		t.Fatal("still unreadable")
	}
	if c, _ := f.contact(id); c.Details.FamilyName != "Berg" {
		t.Fatal("not repaired")
	}
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
}

func TestRepairingDetailsUnderAQueuedEditMarksTheEditFailed(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	_, err := f.s.db.ExecContext(ctx, `UPDATE contact SET details_json = 'not json'`)
	f.must(err)
	f.must(f.s.RepairContactDetails(ctx, id, person("Bo", "Berg"), nil))
	if c, _ := f.contact(id); len(f.pendingContacts()) != 0 || !c.ChangeFailed {
		t.Fatal("not failed")
	}
}

func TestClearingContactsLeavesOtherAccountsAlone(t *testing.T) {
	f := newContactFixture(t)
	other := f.addAccount("Bo", "bo@example.org", 1)
	other.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, other))
	f.must(f.s.ReplaceAddressBooks(ctx, other.ID, []BookListing{{Href: "/other/", Name: "Other"}}))
	books, _ := f.s.AddressBooks(ctx, other.ID)
	_, err := f.s.UpsertRemoteContact(ctx, RemoteContact{Book: books[0].ID, Href: "/other/1", ETag: "e", Details: person("Cia", "Carlsson")})
	f.must(err)
	f.remote("/book/1", person("Bo", "Berg"), "")
	_, err = f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.ClearContacts(ctx, f.account.ID))
	if b, _ := f.s.AddressBooks(ctx, f.account.ID); len(b) != 0 {
		t.Fatal("books left")
	}
	all := f.contacts("")
	if len(all) != 1 || all[0].Details.Name() != "Cia Carlsson" {
		t.Fatalf("left %+v", all)
	}
	if n, _ := f.s.PendingContactChangeCount(ctx, f.account.ID); n != 0 {
		t.Fatal("still queued")
	}
}

func TestAnAccountWithoutCardDAVTakesNoContactsOrEdits(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.account.CardDAV = ""
	f.must(f.s.SaveAccount(ctx, f.account))
	_, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	expectError(t, err, ErrNoCardDAV)
	expectError(t, f.s.UpdateContact(ctx, id, person("Bo", "Own")), ErrNoCardDAV)
	expectError(t, f.s.DeleteContact(ctx, id), ErrNoCardDAV)
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/new/", Name: "New"}}))
	if b, _ := f.s.AddressBooks(ctx, f.account.ID); len(b) != 0 {
		t.Fatal("books kept")
	}
}

// TestAGraphAccountTakesContactEdits: an account whose contacts come over Graph takes books and
// edits without CardDAV.
func TestAGraphAccountTakesContactEdits(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.account.CardDAV, f.account.ContactsVia = "", model.ContactsViaGraph
	f.must(f.s.SaveAccount(ctx, f.account))
	_, err := f.s.CreateContact(ctx, person("Ny", "Person"), nil, f.book.ID)
	f.must(err)
	f.must(f.s.UpdateContact(ctx, id, person("Bo", "Own")))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "me", Name: "Contacts"}}))
	if b, _ := f.s.AddressBooks(ctx, f.account.ID); len(b) != 1 || b[0].Href != "me" {
		t.Fatalf("books %+v", b)
	}
}

func TestAGraphAccountsPhotoWaitsToBeSentApart(t *testing.T) {
	f := newContactFixture(t)
	f.account.ContactsVia = model.ContactsViaGraph
	f.must(f.s.SaveAccount(ctx, f.account))
	f.remote("me/c1", person("Bo", "Berg"), "")
	id := f.contacts("")[0].ID
	f.must(f.s.UpdateContactAndPhoto(ctx, id, person("Bo", "Berg"), []byte{7}))
	f.done(id, "me/c1", "e2", "{}", f.firstPending().Revision)
	photos, err := f.s.PhotosToSend(ctx, f.account.ID)
	f.must(err)
	if len(photos) != 1 || photos[0].Contact != id || !reflect.DeepEqual(photos[0].Photo, []byte{7}) {
		t.Fatalf("photos %+v", photos)
	}
	f.must(f.s.PhotoSent(ctx, id, photos[0].Revision))
	if photos, _ := f.s.PhotosToSend(ctx, f.account.ID); len(photos) != 0 {
		t.Fatal("still waiting")
	}
	f.must(f.s.PhotoGivenUp(ctx, id, photos[0].Revision))
	f.must(f.s.RetryFailedPhoto(ctx, id))
	if photos, _ := f.s.PhotosToSend(ctx, f.account.ID); len(photos) != 1 {
		t.Fatal("not sent again")
	}
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// Contacts held from before the name key are given theirs when the store opens, so a search is in
// the order of the names shown for them too.
func TestNameKeysAreFilledForContactsHeldBefore(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/b.vcf", person("Bo", "Berg"), "")
	f.remote("/book/a.vcf", person("Ann", "Ek"), "")
	if _, err := f.s.db.ExecContext(ctx, `UPDATE contact SET name_key = NULL`); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.fillNameKeys(ctx))
	var missing int
	f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contact WHERE name_key IS NULL`).Scan(&missing))
	found, err := f.s.SearchContacts(ctx, "", nil, 0, 10)
	f.must(err)
	if missing != 0 || !slices.Equal(contactNames(found), []string{"Ann Ek", "Bo Berg"}) {
		t.Errorf("%d without a key, found %q", missing, contactNames(found))
	}
}
