// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// card is a synthetic vCard 4.0.
func card(uid, given, family, email string, extra ...string) string {
	lines := []string{"BEGIN:VCARD", "VERSION:4.0", "UID:" + uid, "FN:" + given + " " + family, "N:" + family + ";" + given + ";;;"}
	if email != "" {
		lines = append(lines, "EMAIL;TYPE=work:"+email)
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VCARD")
	return strings.Join(lines, "\r\n") + "\r\n"
}

const groupCard = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:group-1\r\nKIND:group\r\nFN:Friends\r\nMEMBER:urn:uuid:a\r\nEND:VCARD\r\n"

// harness is a fake CardDAV server and a store with an account pointed at it.
type harness struct {
	t       *testing.T
	ctx     context.Context
	server  *davserver.CardDAV
	store   *store.Store
	path    string
	service *accounts.Service
	account model.Account
}

func withContacts(t *testing.T, syncCollection, cardDAV bool) *harness {
	t.Helper()
	server := davserver.StartCardDAV(t, davserver.Options{NoSyncCollection: !syncCollection})
	path := filepath.Join(t.TempDir(), "engine.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"}
	a := model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)
	a.DisplayName = "Göran"
	if cardDAV {
		a.CardDAV = server.URL("/").String()
	}
	h := &harness{t: t, ctx: context.Background(), server: server, store: st, path: path, account: a,
		service: &accounts.Service{Store: st, Secrets: &fake.Secrets{}, Providers: accounts.NewRegistry(accounts.Standard{})}}
	h.must(st.SaveAccount(h.ctx, a))
	h.must(h.service.Secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("secret")))
	return h
}

func (h *harness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) syncer() *Syncer {
	return NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service})
}

// downSyncer is a syncer whose every connection to the server fails.
func (h *harness) downSyncer() *Syncer {
	down := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })}
	return NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, HTTP: down})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// mustFail is a sync step that is expected to fail.
func (h *harness) mustFail(err error) *SyncError {
	h.t.Helper()
	var se *SyncError
	if !errors.As(err, &se) {
		h.t.Fatalf("want a SyncError, got %v", err)
	}
	return se
}

// names are the stored contacts' names, sorted.
func (h *harness) names() []string {
	h.t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	var out []string
	for _, c := range all {
		out = append(out, c.Details.Name())
	}
	slices.Sort(out)
	return out
}

// serverNames are the fake's person cards' names, sorted.
func (h *harness) serverNames(book *url.URL) []string {
	h.t.Helper()
	var out []string
	for _, text := range h.server.Cards(book) {
		cards, err := vcard.Read([]byte(text))
		h.must(err)
		for _, c := range cards {
			if !c.IsGroup() {
				out = append(out, c.Fields().FormattedName)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (h *harness) contactNamed(name string) model.Contact {
	h.t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	for _, c := range all {
		if c.Details.Name() == name {
			return c
		}
	}
	h.t.Fatalf("no contact %q among %v", name, h.names())
	return model.Contact{}
}

func (h *harness) contact(id model.ContactID) (model.Contact, bool) {
	h.t.Helper()
	c, ok, err := h.store.Contact(h.ctx, id)
	h.must(err)
	return c, ok
}

func (h *harness) book() model.AddressBook {
	h.t.Helper()
	books, err := h.store.AddressBooks(h.ctx, h.account.ID)
	h.must(err)
	if len(books) == 0 {
		h.t.Fatal("no address book")
	}
	return books[0]
}

func (h *harness) pending() []store.PendingContactChange {
	h.t.Helper()
	p, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
	h.must(err)
	return p
}

// serverCard is the parsed card the fake holds under uid.
func (h *harness) serverCard(book *url.URL, uid string) vcard.Card {
	h.t.Helper()
	text, ok := h.server.Cards(book)[uid]
	if !ok {
		h.t.Fatalf("no card %q on the server", uid)
	}
	cards, err := vcard.Read([]byte(text))
	if err != nil || len(cards) == 0 {
		h.t.Fatalf("unreadable card %q: %v", uid, err)
	}
	return cards[0]
}

// exec runs SQL on the store's database from the side, as a damaged store would be.
func (h *harness) exec(query string) {
	h.t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: h.path}).EscapedPath()+"?_pragma=busy_timeout(10000)")
	h.must(err)
	defer db.Close()
	_, err = db.Exec(query)
	h.must(err)
}

func phones(c vcard.Card) []string {
	var out []string
	for _, p := range c.Fields().Phones {
		out = append(out, p.Value)
	}
	return out
}

func TestFirstSyncBringsEveryBookAndCard(t *testing.T) {
	h := withContacts(t, true, true)
	work := h.server.AddBook("Work", false)
	home := h.server.AddBook("Home", false)
	h.server.PutCard(card("a", "Ann", "Ek", ""), "a", work)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", work)
	h.server.PutCard(card("c", "Cia", "Ceder", ""), "c", work)
	h.server.PutCard(groupCard, "group-1", work)
	h.server.PutCard(card("d", "Dan", "Dahl", ""), "d", home)
	h.server.PutCard(card("e", "Eva", "Ek", ""), "e", home)

	h.must(h.syncer().Sync(h.ctx))

	books, err := h.store.AddressBooks(h.ctx, h.account.ID)
	h.must(err)
	var bookNames []string
	for _, b := range books {
		bookNames = append(bookNames, b.Name)
	}
	slices.Sort(bookNames)
	if !slices.Equal(bookNames, []string{"Home", "Work"}) {
		t.Fatalf("books %v", bookNames)
	}
	if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Bo Berg", "Cia Ceder", "Dan Dahl", "Eva Ek"}) {
		t.Fatalf("names %v", got)
	}
	if n := len(h.server.Cards(work)); n != 4 {
		t.Fatalf("the group was touched: %d cards", n)
	}
}

func TestALaterSyncAppliesChangesAndRemovals(t *testing.T) {
	for _, syncCollection := range []bool{true, false} {
		h := withContacts(t, syncCollection, true)
		book := h.server.AddBook("Work", false)
		h.server.PutCard(card("a", "Ann", "Ek", ""), "a", book)
		h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
		s := h.syncer()
		h.must(s.Sync(h.ctx))
		if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Bo Berg"}) {
			t.Fatalf("sync-collection %v: names %v", syncCollection, got)
		}

		h.server.PutCard(card("a", "Anna", "Ek", ""), "a", book)
		h.server.RemoveCard("b", book)
		h.server.PutCard(card("c", "Cia", "Ceder", ""), "c", book)
		h.must(s.Sync(h.ctx))

		if got := h.names(); !slices.Equal(got, []string{"Anna Ek", "Cia Ceder"}) {
			t.Fatalf("sync-collection %v: names %v", syncCollection, got)
		}
	}
}

func TestAnInvalidTokenFallsBackToTheFullListing(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	for uid, name := range map[string]string{"a": "Ann", "b": "Bo", "c": "Cia"} {
		h.server.PutCard(card(uid, name, "Ek", ""), uid, book)
	}
	s := h.syncer()
	h.must(s.Sync(h.ctx))

	h.server.ForgetSyncTokens()
	h.server.RemoveCard("b", book)
	h.server.PutCard(card("c", "Cecilia", "Ek", ""), "c", book)
	h.must(s.Sync(h.ctx))

	if got := h.names(); !slices.Equal(got, h.serverNames(book)) || !slices.Equal(got, []string{"Ann Ek", "Cecilia Ek"}) {
		t.Fatalf("names %v, server %v", got, h.serverNames(book))
	}
}

// Google's CardDAV refuses sync-collection without a token (#162): the first sync lists the book
// by its ETags under the token the book itself gives, and later syncs go on from that token.
func TestOnGooglesCardDAVTheFirstSyncListsTheBookAndLaterOnesGoOnFromItsToken(t *testing.T) {
	h := withContacts(t, true, true)
	h.server.BeGoogle()
	book := h.server.AddBook("Address Book", false)
	h.server.PutCard(card("a", "Ann", "Ek", ""), "a", book)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	s.googleCardDAVHost = h.server.URL("/").Hostname()
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Bo Berg"}) {
		t.Fatalf("first sync: names %v", got)
	}

	h.server.RemoveCard("b", book)
	h.server.PutCard(card("c", "Cia", "Ek", ""), "c", book)
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Cia Ek"}) {
		t.Fatalf("later sync: names %v", got)
	}
}

// Google answers a token it no longer knows with a 400 naming valid-sync-token: the book is
// listed again under its own token, and the sync after goes on from that token without a listing.
func TestOnGooglesCardDAVAnExpiredTokenListsTheBookOnceAndGoesOnFromItsToken(t *testing.T) {
	h := withContacts(t, true, true)
	h.server.BeGoogle()
	book := h.server.AddBook("Address Book", false)
	h.server.PutCard(card("a", "Ann", "Ek", ""), "a", book)
	s := h.syncer()
	s.googleCardDAVHost = h.server.URL("/").Hostname()
	h.must(s.Sync(h.ctx))

	h.server.ForgetSyncTokens()
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Bo Berg"}) {
		t.Fatalf("after the expired token: names %v", got)
	}

	before := len(h.server.Requests())
	h.server.PutCard(card("c", "Cia", "Ek", ""), "c", book)
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Ann Ek", "Bo Berg", "Cia Ek"}) {
		t.Fatalf("the sync after: names %v", got)
	}
	for _, r := range h.server.Requests()[before:] {
		if r.Method == "PROPFIND" && r.Path == book.Path {
			t.Fatalf("the sync after listed the book again")
		}
	}
}

func TestAnUnchangedBookIsNotListedAgain(t *testing.T) {
	for _, syncCollection := range []bool{true, false} {
		h := withContacts(t, syncCollection, true)
		book := h.server.AddBook("Work", false)
		h.server.PutCard(card("a", "Ann", "Ek", ""), "a", book)
		s := h.syncer()
		h.must(s.Sync(h.ctx))
		before := len(h.server.Requests())
		h.must(s.Sync(h.ctx))
		for _, r := range h.server.Requests()[before:] {
			if r.Method == "REPORT" || (r.Method == "PROPFIND" && strings.HasPrefix(r.Path, book.Path)) {
				t.Fatalf("sync-collection %v: an unchanged book was read again: %s %s", syncCollection, r.Method, r.Path)
			}
		}
	}
}

func TestTheOwnersCreateEditAndDeleteReachTheServer(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "", "X-SOCIALPROFILE;TYPE=x:https://social.example.org/bo"), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))

	created, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person",
		Emails: []model.Labeled{{Label: "home", Value: "ny@example.org"}}}, nil, h.book().ID)
	h.must(err)
	h.must(s.RunChanges(h.ctx))
	var newCard vcard.Card
	for uid := range h.server.Cards(book) {
		if uid != "b" {
			newCard = h.serverCard(book, uid)
		}
	}
	if !strings.HasPrefix(newCard.UID(), "urn:uuid:") {
		t.Fatalf("uid %q", newCard.UID())
	}
	if e := newCard.Fields().Emails; len(e) != 1 || e[0].Value != "ny@example.org" {
		t.Fatalf("emails %v", e)
	}
	if len(h.pending()) != 0 {
		t.Fatal("the create is still queued")
	}

	bo := h.contactNamed("Bo Berg")
	edited := bo.Details
	edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
	h.must(h.store.UpdateContact(h.ctx, bo.ID, edited))
	h.must(s.RunChanges(h.ctx))
	boCard := h.serverCard(book, "b")
	if got := phones(boCard); !slices.Equal(got, []string{"+46 70 000 00 00"}) {
		t.Fatalf("phones %v", got)
	}
	has := func(name string) bool {
		return slices.ContainsFunc(boCard.Properties, func(p vcard.Property) bool { return p.Name == name })
	}
	if !has("X-SOCIALPROFILE") || !has("REV") {
		t.Fatalf("card %s", h.server.Cards(book)["b"])
	}

	h.must(h.store.DeleteContact(h.ctx, bo.ID))
	h.must(h.store.DeleteContact(h.ctx, created))
	h.must(s.RunChanges(h.ctx))
	if n := len(h.server.Cards(book)); n != 0 {
		t.Fatalf("%d cards left on the server", n)
	}
	if got := h.names(); len(got) != 0 || len(h.pending()) != 0 {
		t.Fatalf("left %v, pending %d", got, len(h.pending()))
	}
}

func TestA30CardEditedIsWrittenBackAs30WithItsUnknownPropertiesKept(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	old := strings.Join([]string{"BEGIN:VCARD", "VERSION:3.0", "UID:old", "FN:Bo Berg", "N:Berg;Bo;;;",
		"X-ABUID:5C0F1A2B-1111-2222-3333-444455556666:ABPerson", "item1.X-ABDATE:2010-05-01",
		"item1.X-ABLabel:_$!<Anniversary>!$_", "END:VCARD"}, "\r\n") + "\r\n"
	h.server.PutCard(old, "old", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	edited := bo.Details
	edited.Organization = "Exempel AB"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, edited))

	h.must(s.RunChanges(h.ctx))

	back := h.serverCard(book, "old")
	if back.Version != "3.0" {
		t.Fatalf("written as %q", back.Version)
	}
	if back.Fields().Organization != "Exempel AB" {
		t.Fatalf("organization %q", back.Fields().Organization)
	}
	for _, name := range []string{"X-ABUID", "X-ABDATE", "X-ABLABEL"} {
		if !slices.ContainsFunc(back.Properties, func(p vcard.Property) bool { return strings.EqualFold(p.Name, name) }) {
			t.Fatalf("%s lost: %s", name, h.server.Cards(book)["old"])
		}
	}
}

func TestADeleteWhileTheCreateIsSentLeavesNoCard(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.must(h.syncer().Sync(h.ctx))
	details := model.ContactDetails{GivenName: "Ny", FamilyName: "Person"}
	id, err := h.store.CreateContact(h.ctx, details, nil, h.book().ID)
	h.must(err)
	// The create's PUT goes out, and the owner deletes the contact before it is answered.
	sent := h.pending()[0]
	data := vcard.Write(NewCard(details))
	href := book.ResolveReference(&url.URL{Path: "orphan.vcf"})
	client := dav.NewCardDAV(dav.Client{User: "jk@example.org", Password: model.NewSecret("secret")}, book)
	put, err := client.Put(h.ctx, href, data, "")
	etag := put.ETag
	h.must(err)
	h.must(h.store.DeleteContact(h.ctx, id))
	h.must(h.store.ContactChangeDone(h.ctx, id, store.ContactDone{Href: href.String(), ETag: etag, VCard: data, Revision: sent.Revision}))

	h.must(h.syncer().RunChanges(h.ctx))

	if n := len(h.server.Cards(book)); n != 0 {
		t.Fatalf("%d cards on the server", n)
	}
	if _, ok := h.contact(id); ok {
		t.Fatal("the contact stayed")
	}
}

// lostCreate is a contact whose create landed on the server but whose answer never came.
func (h *harness) lostCreate(s *Syncer) model.ContactID {
	h.t.Helper()
	id, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person"}, nil, h.book().ID)
	h.must(err)
	h.server.DropNextPutAnswer()
	h.mustFail(s.RunChanges(h.ctx))
	return id
}

func TestACreateWhoseAnswerWasLostIsNotDuplicated(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	if n := len(h.server.Cards(book)); n != 1 {
		t.Fatalf("%d cards", n)
	}
	c, _ := h.contact(id)
	edited := c.Details
	edited.Organization = "Exempel AB"
	h.must(h.store.UpdateContact(h.ctx, id, edited))

	h.must(s.RunChanges(h.ctx))

	cards := h.server.Cards(book)
	if len(cards) != 1 {
		t.Fatalf("%d cards", len(cards))
	}
	for uid := range cards {
		if org := h.serverCard(book, uid).Fields().Organization; org != "Exempel AB" {
			t.Fatalf("organization %q", org)
		}
	}
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Ny Person"}) {
		t.Fatalf("names %v", got)
	}
}

// #141: a server that keeps each new card under a name of its own (Google) takes the retry of a
// create whose answer was lost as a second card, since the first one's name is never learnt.
func TestALostCreateOnAServerThatRenamesIsNotDuplicated(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.RenameNew()
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.lostCreate(s)
	if n := len(h.server.Cards(book)); n != 1 {
		t.Fatalf("%d cards after the lost answer", n)
	}

	h.must(s.RunChanges(h.ctx))

	if n := len(h.server.Cards(book)); n != 1 {
		t.Fatalf("%d cards after the retry", n)
	}
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
}

// #141: two cards on the server that could be the lost create's are not guessed between.
func TestALostCreateWithTwoLookalikesOnTheServerFails(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.RenameNew()
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	h.server.PutCard(card("other", "Ny", "Person", ""), "other", book)

	h.must(s.RunChanges(h.ctx))

	if n := len(h.server.Cards(book)); n != 2 {
		t.Fatalf("%d cards after the retry", n)
	}
	if c, ok := h.contact(id); !ok || !c.ChangeFailed {
		t.Fatal("the create is not marked failed")
	}
}

func TestARetriedCreateKeepsAnotherClientsEdits(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	// Another client edits the card that landed.
	var name, text string
	for name, text = range h.server.Cards(book) {
	}
	other := strings.Replace(text, "END:VCARD", "NOTE:From the other client\r\nX-SOCIALPROFILE:https://social.example.org/ny\r\nEND:VCARD", 1)
	h.server.PutCard(other, name, book)
	c, _ := h.contact(id)
	edited := c.Details
	edited.Organization = "Exempel AB"
	h.must(h.store.UpdateContact(h.ctx, id, edited))

	h.must(s.RunChanges(h.ctx))

	final := h.serverCard(book, name)
	f := final.Fields()
	if f.Organization != "Exempel AB" || f.Note != "From the other client" {
		t.Fatalf("organization %q, note %q", f.Organization, f.Note)
	}
	if !slices.ContainsFunc(final.Properties, func(p vcard.Property) bool { return p.Name == "X-SOCIALPROFILE" }) {
		t.Fatal("the other client's property was lost")
	}
}

func TestADeleteAfterALostCreateAnswerRemovesTheCard(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	h.must(h.store.DeleteContact(h.ctx, id))

	h.must(s.RunChanges(h.ctx))

	if n := len(h.server.Cards(book)); n != 0 {
		t.Fatalf("%d cards", n)
	}
	if _, ok := h.contact(id); ok {
		t.Fatal("the contact stayed")
	}
}

func TestADeletedCreateNeverSentIsDroppedWithoutARequest(t *testing.T) {
	h := withContacts(t, true, true)
	h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person"}, nil, h.book().ID)
	h.must(err)
	h.must(h.store.DeleteContact(h.ctx, id))
	if len(h.names()) != 0 {
		t.Fatal("a deleted contact is shown")
	}
	before := len(h.server.Requests())
	h.must(s.RunChanges(h.ctx))
	if n := len(h.server.Requests()) - before; n != 0 {
		t.Fatalf("%d requests", n)
	}
	if _, ok := h.contact(id); ok {
		t.Fatal("the contact stayed")
	}
}

func TestAConflictKeepsTheOwnersEditAndTheServersVersion(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	own := bo.Details
	own.DisplayName = "Bo Own"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, own))
	serverText := card("b", "Bo", "Server", "")
	h.server.PutCard(serverText, "b", book)

	h.must(s.Sync(h.ctx))

	after, _ := h.contact(bo.ID)
	if after.Details.Name() != "Bo Server" || after.Conflict == nil || after.Conflict.Name() != "Bo Own" {
		t.Fatalf("after %+v", after)
	}
	if h.server.Cards(book)["b"] != serverText {
		t.Fatal("the server's card was written over")
	}
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
}

func TestAnEditDuringASendThatMeetsAConflictIsHeld(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	first := bo.Details
	first.Organization = "First AB"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, first))
	// Another client renames the card, and the owner edits again while the send is in flight.
	serverText := card("b", "Bo", "Server", "")
	h.server.PutCard(serverText, "b", book)
	second := first
	second.Organization = "Second AB"
	edited := false
	h.server.BeforeNextPut(func() { edited = h.store.UpdateContact(h.ctx, bo.ID, second) == nil })

	h.must(s.RunChanges(h.ctx))
	h.must(s.Sync(h.ctx))

	if !edited {
		t.Fatal("the edit during the send failed")
	}
	if h.server.Cards(book)["b"] != serverText {
		t.Fatal("the server's card was written over")
	}
	after, _ := h.contact(bo.ID)
	if after.Details.FamilyName != "Server" || after.Conflict == nil ||
		after.Conflict.Organization != "Second AB" || after.Conflict.FamilyName != "Berg" {
		t.Fatalf("after %+v conflict %+v", after.Details, after.Conflict)
	}
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
}

func TestADeleteThatMeetsAConflictIsAFailedChange(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	h.must(h.store.DeleteContact(h.ctx, bo.ID))
	serverText := card("b", "Bo", "Server", "")
	h.server.PutCard(serverText, "b", book)

	h.must(s.Sync(h.ctx))

	if h.server.Cards(book)["b"] != serverText {
		t.Fatal("the server's card was deleted or written over")
	}
	after := h.contactNamed("Bo Server")
	if after.ID != bo.ID || !after.ChangeFailed || after.Conflict != nil {
		t.Fatalf("after %+v", after)
	}
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
}

func TestAGoneBookFailsAQueuedChange(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	own := bo.Details
	own.DisplayName = "Bo Own"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, own))
	h.server.RemoveBook(book)

	_ = s.Sync(h.ctx)

	after, ok := h.contact(bo.ID)
	if !ok || !after.ChangeFailed || after.Details.Name() != "Bo Own" {
		t.Fatalf("after %+v (held %v)", after, ok)
	}
}

func TestAnAccountWithoutCardDAVSyncsNothing(t *testing.T) {
	for _, off := range []string{"no address", "turned off", "graph"} {
		h := withContacts(t, true, off != "no address")
		switch off {
		case "turned off":
			h.account.CardDAVOff = true
		case "graph":
			h.account.ContactsVia = model.ContactsViaGraph
		}
		book := h.server.AddBook("Work", false)
		h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
		s := h.syncer()
		h.must(s.Sync(h.ctx))
		h.must(s.RunChanges(h.ctx))
		if n := len(h.server.Requests()); n != 0 {
			t.Fatalf("%s: %d requests", off, n)
		}
		books, err := h.store.AddressBooks(h.ctx, h.account.ID)
		h.must(err)
		if len(books) != 0 || len(h.names()) != 0 {
			t.Fatalf("%s: books %v, contacts %v", off, books, h.names())
		}
	}
}

func TestARetiredSyncerDoesNothing(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	s.Retire()
	if err := s.Sync(h.ctx); !errors.Is(err, &SyncError{Kind: KindCancelled}) {
		t.Fatalf("err %v", err)
	}
	if len(h.names()) != 0 {
		t.Fatal("a retired syncer synced")
	}
}

// mail is a store whose account has an Inbox holding mail from senders, all in Other.
func (h *harness) mail(senders ...string) model.FolderID {
	h.t.Helper()
	h.must(h.store.ReplaceFolders(h.ctx, h.account.ID, []model.Folder{{Account: h.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	inbox := folders[0].ID
	var rows []model.MessageRow
	for i, from := range senders {
		rows = append(rows, model.MessageRow{UID: uint32(i + 1), Thread: model.ThreadID(from), From: model.Address{Email: from},
			Subject: from, InboxClass: model.InboxOther})
	}
	_, err = h.store.UpsertMessages(h.ctx, inbox, rows)
	h.must(err)
	return inbox
}

// classes is each message's class by its sender.
func (h *harness) classes(inbox model.FolderID) map[string]model.InboxClass {
	h.t.Helper()
	rows, err := h.store.List(h.ctx, store.ListQuery{Folder: inbox}, store.Cursor{}, 50)
	h.must(err)
	out := map[string]model.InboxClass{}
	for _, r := range rows {
		out[r.Row.From.Email] = r.Row.InboxClass
	}
	return out
}

func TestAContactsStoredMailMovesToFocused(t *testing.T) {
	h := withContacts(t, true, true)
	inbox := h.mail("bo@example.org", "shop@example.org")
	h.must(h.store.SetOverride(h.ctx, "shop@example.org", model.InboxOther))
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "bo@example.org"), "b", book)
	h.server.PutCard(card("s", "Shop", "Example", "shop@example.org"), "s", book)

	h.must(h.syncer().Sync(h.ctx))

	got := h.classes(inbox)
	if got["bo@example.org"] != model.InboxFocused || got["shop@example.org"] != model.InboxOther {
		t.Fatalf("classes %v", got)
	}
}

func TestAnOwnContactSortsMailEvenWhenTheServerIsDown(t *testing.T) {
	h := withContacts(t, true, true)
	inbox := h.mail("bo@example.org")
	h.server.AddBook("Work", false)
	h.must(h.syncer().Sync(h.ctx))
	book := h.book()
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo", Emails: []model.Labeled{{Value: "bo@example.org"}}}, nil, book.ID)
	h.must(err)

	h.mustFail(h.downSyncer().Sync(h.ctx))

	if got := h.classes(inbox); got["bo@example.org"] != model.InboxFocused {
		t.Fatalf("classes %v", got)
	}
}

// storedContacts is every contact the store holds that the list shows, read page by page.
func storedContacts(ctx context.Context, st *store.Store) ([]model.Contact, error) {
	var all []model.Contact
	var at store.ContactAt
	for {
		page, next, more, err := st.ContactsAfter(ctx, nil, "", at, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		at = next
	}
}
