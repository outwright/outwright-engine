// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	contactscmd "github.com/outwright/outwright-engine/commands/contacts"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

var ctx = context.Background()

type kicks struct {
	mu  sync.Mutex
	ids []model.AccountID
}

func (k *kicks) Changed(id model.AccountID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ids = append(k.ids, id)
}

func (k *kicks) all() []model.AccountID {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.ids)
}

// fixture is a fake IMAP, SMTP and CardDAV server, one account on them with its address books, and
// the contact commands.
type fixture struct {
	t        *testing.T
	imap     *imapserver.Server
	smtp     *smtpserver.Server
	carddav  *davserver.CardDAV
	book     *url.URL
	env      *mailtest.Env
	account  model.Account
	registry *commands.Registry
	kicks    *kicks
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, contactscmd.Limits{})
}

func newFixtureWith(t *testing.T, limits contactscmd.Limits) *fixture {
	t.Helper()
	f := &fixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		carddav: davserver.StartCardDAV(t, davserver.Options{}), kicks: &kicks{}}
	f.book = f.carddav.AddBook("Contacts", false)
	f.env = mailtest.NewWith(t, mailtest.Options{DAV: true})
	f.registry = commands.NewRegistry()
	deps := contactscmd.Deps{DAV: f.env.DAV, Mail: f.kicks, Limits: limits}
	for _, s := range slices.Concat(contactscmd.Read(deps), contactscmd.Change(deps), contactscmd.App(deps)) {
		f.registry.Add(s)
	}
	return f
}

func (f *fixture) connect() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) { a.CardDAV, a.CalDAVOff = f.carddav.URL("/").String(), true })
}

// card is a synthetic vCard 4.0.
func card(uid, given, family string, extra ...string) string {
	lines := append([]string{"BEGIN:VCARD", "VERSION:4.0", "UID:" + uid, "FN:" + given + " " + family, "N:" + family + ";" + given + ";;;"}, extra...)
	return strings.Join(append(lines, "END:VCARD"), "\r\n") + "\r\n"
}

type nobody struct{}

func (nobody) Progress(string) {}
func (nobody) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("no one to ask")
}

func (f *fixture) run(name string, params map[string]string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved}, nobody{})
}

func answer[T any](f *fixture, name string, params map[string]string) T {
	f.t.Helper()
	res, err := f.run(name, params)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	var out T
	b, err := json.Marshal(res.Payload)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func code(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

func names(list []contactscmd.Contact) []string {
	out := []string{}
	for _, c := range list {
		out = append(out, c.Name)
	}
	return out
}

func (f *fixture) idOf(name string) string {
	f.t.Helper()
	for _, c := range answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": name}).Contacts {
		if c.Name == name {
			return c.ID
		}
	}
	f.t.Fatalf("no contact %q", name)
	return ""
}

// onePixel is a PNG of one pixel.
const onePixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/q842iQAAAABJRU5ErkJggg=="

func (f *fixture) list(params map[string]string) []string {
	f.t.Helper()
	return names(answer[contactscmd.SearchAnswer](f, "contacts.list", params).Contacts)
}

func objects(t *testing.T, list []map[string]string) string {
	t.Helper()
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// failedParam is the param a failure names.
func failedParam(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Param
	}
	return ""
}

// pages reads a command page by page, the first page asked with params and each later one by the
// cursor alone, and answers every page's names.
func (f *fixture) pages(name string, params map[string]string) [][]string {
	f.t.Helper()
	var out [][]string
	cursor := ""
	for n := 0; ; n++ {
		if n > 12 {
			f.t.Fatal("the pages never end")
		}
		spec, resolved, err := f.registry.Resolve(name, params)
		if err != nil {
			f.t.Fatal(err)
		}
		res, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor}, nobody{})
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, names(res.Payload.(contactscmd.SearchAnswer).Contacts))
		if res.Next == "" {
			return out
		}
		cursor, params = res.Next, nil
	}
}

// conflicted edits the contact's organisation here, has the server change it to "Theirs AB"
// meanwhile, and sends the edit: the server answers 412 and the owner's version is held as a
// conflict.
func (f *fixture) conflicted(id, uid, given, family string) {
	f.t.Helper()
	if _, err := f.run("contacts.update", map[string]string{"id": id, "organization": "Mine AB"}); err != nil {
		f.t.Fatal(err)
	}
	f.carddav.PutCard(card(uid, given, family, "ORG:Theirs AB"), uid, f.book)
	f.env.SendChanges(f.t)
}

func (f *fixture) conflicts() []contactscmd.Conflict {
	f.t.Helper()
	return answer[contactscmd.ConflictsAnswer](f, "contacts.conflicts", nil).Conflicts
}

func values(list []contactscmd.Labeled) []string {
	out := []string{}
	for _, l := range list {
		out = append(out, l.Value)
	}
	return out
}

// The contact commands over a CardDAV server, eight contacts in three address books (one read-only),
// pages of two and never more than three.
func TestContactsLife(t *testing.T) {
	f := newFixtureWith(t, contactscmd.Limits{SearchDefault: 2, SearchMax: 3, ListDefault: 2, ListMax: 3})
	friends := f.carddav.AddBook("Friends", false)
	shared := f.carddav.AddBook("Shared", true)
	f.carddav.PutCard(card("a", "Ann", "Ek", "ORG:Example AB", "TEL;TYPE=cell:031 11"), "a", f.book)
	f.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+46 70 123 45 67", "TITLE:Buyer",
		"NOTE:Met at the fair.", "ADR;TYPE=work:;;Storgatan 1;Lund;;222 22;Sweden"), "b", f.book)
	f.carddav.PutCard(card("l", "Anna", "Lind", "EMAIL;TYPE=work:anna@example.org", "PHOTO:data:image/png;base64,"+onePixel), "l", f.book)
	f.carddav.PutCard(card("d1", "Daniel", "Berg", "TEL;TYPE=cell:+46 8 555 12"), "d1", f.book)
	f.carddav.PutCard(card("d2", "Dan", "Berg", "TEL;TYPE=cell:0702320003"), "d2", f.book)
	f.carddav.PutCard(card("c", "Cia", "Ek", "EMAIL:Anna@Example.org"), "c", friends)
	f.carddav.PutCard(card("d3", "Dan", "Berg", "EMAIL:dan@example.org"), "d3", friends)
	f.carddav.PutCard(card("s", "Sam", "Shared"), "s", shared)
	f.connect()
	bookID := func(name string) string {
		for _, b := range answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books {
			if b.Name == name {
				return b.ID
			}
		}
		t.Fatalf("no book %q", name)
		return ""
	}
	everyone := []string{"Ann Ek", "Anna Lind", "Bo Berg", "Cia Ek", "Dan Berg", "Dan Berg", "Daniel Berg", "Sam Shared"}
	flat := func(pages [][]string) []string { return slices.Concat(pages...) }

	if !t.Run("a search finds contacts by name, address, phone or company, in the order of the names, in pages with no gap and no repeat", func(t *testing.T) {
		pages := f.pages("contacts.search", nil)
		if got := flat(pages); !slices.Equal(got, everyone) || len(pages[0]) != 2 {
			t.Errorf("every contact, pages %q", pages)
		}
		for query, want := range map[string][]string{"bo@example": {"Bo Berg"}, "1234567": {"Bo Berg"}, "example ab": {"Ann Ek"}, "070": {"Bo Berg", "Dan Berg"}} {
			if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": query}).Contacts); !slices.Equal(got, want) {
				t.Errorf("%q found %q", query, got)
			}
		}
		if got := flat(f.pages("contacts.search", map[string]string{"query": "berg", "limit": "1"})); !slices.Equal(got, []string{"Bo Berg", "Dan Berg", "Dan Berg", "Daniel Berg"}) {
			t.Errorf("berg page by page %q", got)
		}
		if pages := f.pages("contacts.search", map[string]string{"limit": "500"}); len(pages[0]) != 3 {
			t.Errorf("a page asked at 500 is %q, the most is 3", pages[0])
		}
		bo := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "Bo"}).Contacts
		if len(bo) != 1 || bo[0].Account != string(f.account.ID) || len(bo[0].Emails) != 1 || bo[0].Emails[0].Value != "bo@example.org" {
			t.Errorf("Bo %+v", bo)
		}
		if _, err := model.ParseContactID(bo[0].ID); err != nil {
			t.Errorf("id %q", bo[0].ID)
		}
	}) {
		return
	}
	if !t.Run("a search is limited to a book or an account, and a book that is no id is refused", func(t *testing.T) {
		inFriends := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "dan", "book": bookID("Friends")}).Contacts
		if len(inFriends) != 1 || inFriends[0].Book != bookID("Friends") {
			t.Errorf("in Friends %+v", inFriends)
		}
		if got := flat(f.pages("contacts.search", map[string]string{"account": string(f.account.ID)})); len(got) != 8 {
			t.Errorf("in the account %q", got)
		}
		if got := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"account": "nobody"}).Contacts; len(got) != 0 {
			t.Errorf("in no account %q", names(got))
		}
		if _, err := f.run("contacts.search", map[string]string{"book": "x"}); code(err) != protocol.CodeResolveFailed || failedParam(err) != "book" {
			t.Errorf("a book that is no id: %v", err)
		}
		spec, resolved, _ := f.registry.Resolve("contacts.search", nil)
		if _, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: "garbage"}, nobody{}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a cursor no list gave: %v", err)
		}
	}) {
		return
	}
	if !t.Run("the Contacts tab lists the books chosen narrowed by text or address, in pages", func(t *testing.T) {
		all := f.list(nil)
		if len(all) != 2 || len(flat(f.pages("contacts.list", nil))) != 8 {
			t.Errorf("a page of %q", all)
		}
		for text, want := range map[string][]string{"lin": {"Anna Lind"}, "ANNA@ex": {"Cia Ek", "Anna Lind"}} {
			if got := f.list(map[string]string{"query": text}); !slices.Equal(got, want) {
				t.Errorf("%q: %q", text, got)
			}
		}
		if got := f.list(map[string]string{"books": bookID("Friends")}); !slices.Equal(got, []string{"Dan Berg", "Cia Ek"}) {
			t.Errorf("one book %q", got)
		}
		for _, b := range answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books {
			if b.Via != "cardDAV" {
				t.Errorf("book %+v", b)
			}
		}
		if got := f.list(map[string]string{"email": "ANNA@example.org"}); !slices.Equal(got, []string{"Cia Ek", "Anna Lind"}) {
			t.Errorf("by address %q", got)
		}
		if got := f.list(map[string]string{"email": "nobody@example.org"}); len(got) != 0 {
			t.Errorf("no one %q", got)
		}
		walked := f.pages("contacts.list", map[string]string{"limit": "2"})
		if len(walked[0]) != 2 || len(flat(walked)) != 8 || len(slices.Compact(slices.Sorted(slices.Values(flat(walked))))) != 7 {
			t.Errorf("pages %q", walked)
		}
		if got := f.pages("contacts.list", map[string]string{"limit": "500"}); len(got[0]) != 3 {
			t.Errorf("a page asked at 500 is %q, the most is 3", got[0])
		}
		spec, resolved, _ := f.registry.Resolve("contacts.list", nil)
		if _, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: "v1.nonsense"}, nobody{}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a cursor of no one's: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a contact is read with all its details, and its photo on its own", func(t *testing.T) {
		id := f.idOf("Bo Berg")
		got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact
		if got.GivenName != "Bo" || got.FamilyName != "Berg" || got.Title != "Buyer" || got.Note != "Met at the fair." ||
			len(got.Addresses) != 1 || got.Addresses[0].Locality != "Lund" || got.Photo {
			t.Errorf("read %+v", got)
		}
		if _, err := f.run("contacts.get", map[string]string{"id": "c999"}); code(err) != protocol.CodeNotFound {
			t.Errorf("no such contact: %v", err)
		}
		if _, err := f.run("contacts.get", map[string]string{"id": "e1"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("an event's id: %v", err)
		}
		anna := f.idOf("Anna Lind")
		if row := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": anna}).Contact; !row.Photo {
			t.Errorf("Anna %+v", row)
		}
		photo := answer[contactscmd.PhotoAnswer](f, "contacts.photo", map[string]string{"id": anna, "fetch": "yes"})
		if photo.ID != anna || photo.Data != onePixel {
			t.Errorf("photo %+v", photo)
		}
		if none := answer[contactscmd.PhotoAnswer](f, "contacts.photo", map[string]string{"id": id}); none.Data != "" {
			t.Errorf("Bo's photo %+v", none)
		}
		if _, err := f.run("contacts.photo", map[string]string{"id": "c999"}); code(err) != protocol.CodeNotFound {
			t.Errorf("no such contact: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a contact made here is found at once and reaches the server, its account's queue told", func(t *testing.T) {
		made := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"given_name": "Cy", "family_name": "Dahl",
			"emails": "cy@example.org, cy.dahl@example.org", "phones": "+46 8 123 456"}).Contact
		if made.Name != "Cy Dahl" || len(made.Emails) != 2 || len(made.Phones) != 1 {
			t.Fatalf("made %+v", made)
		}
		if f.idOf("Cy Dahl") != made.ID {
			t.Error("not found")
		}
		if got := f.kicks.all(); !slices.Equal(got, []model.AccountID{f.account.ID}) {
			t.Errorf("told %v", got)
		}
		f.env.SendChanges(t)
		var on string
		for _, c := range f.carddav.Cards(f.book) {
			if strings.Contains(c, "Dahl;Cy") {
				on = c
			}
		}
		if !strings.Contains(on, "cy.dahl@example.org") {
			t.Errorf("on the server %q", on)
		}
		if _, err := f.run("contacts.create", map[string]string{"note": "nobody"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a contact with no name: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an edit changes what is given and keeps the rest, a list given replaces the list and keeps the labels of what stays", func(t *testing.T) {
		id := f.idOf("Bo Berg")
		got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id,
			"emails": "BO@example.org, bo.berg@example.org", "phones": "+46 70 123 45 67"}).Contact
		if len(got.Emails) != 2 || got.Emails[0].Label == "" || got.Emails[1].Label != "" || len(got.Phones) != 1 || got.Phones[0].Label == "" {
			t.Fatalf("labels %+v", got)
		}
		f.env.SendChanges(t)
		if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(strings.ToLower(c), "type=work") || !strings.Contains(strings.ToLower(c), "type=cell") {
			t.Errorf("on the server %q", c)
		}
		got = answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id, "organization": "Berg & Co",
			"phones": "+46 70 999 99 99"}).Contact
		if got.Organization != "Berg & Co" || len(got.Emails) != 2 || len(got.Phones) != 1 || got.Phones[0].Value != "+46 70 999 99 99" {
			t.Fatalf("edited %+v", got)
		}
		f.env.SendChanges(t)
		if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "Berg & Co") || !strings.Contains(c, "+46 70 999 99 99") ||
			strings.Contains(c, "123 45 67") || !strings.Contains(c, "bo.berg@example.org") {
			t.Errorf("on the server %q", c)
		}
	}) {
		return
	}
	if !t.Run("one address or number is added or removed with the others kept, and the whole list and one of it are not given together", func(t *testing.T) {
		id := f.idOf("Daniel Berg")
		got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id, "add_emails": "d.berg@example.org, D.BERG@example.org",
			"add_phones": "+46 8 123 456"}).Contact
		if !slices.Equal(values(got.Emails), []string{"d.berg@example.org"}) || !slices.Equal(values(got.Phones), []string{"+46 8 555 12", "+46 8 123 456"}) {
			t.Fatalf("added %+v", got)
		}
		got = answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id, "remove_emails": "D.BERG@example.org; nobody@example.org",
			"remove_phones": "+46 8 555 12"}).Contact
		if len(got.Emails) != 0 || !slices.Equal(values(got.Phones), []string{"+46 8 123 456"}) {
			t.Fatalf("removed %+v", got)
		}
		f.env.SendChanges(t)
		if c := f.carddav.Cards(f.book)["d1"]; strings.Contains(c, "d.berg@example.org") || strings.Contains(c, "555 12") || !strings.Contains(c, "123 456") {
			t.Errorf("on the server %q", c)
		}
		for params, param := range map[[2]string]string{{"emails", "add_emails"}: "add_emails", {"emails", "remove_emails"}: "remove_emails",
			{"phones", "add_phones"}: "add_phones", {"phones", "remove_phones"}: "remove_phones"} {
			_, err := f.run("contacts.update", map[string]string{"id": id, params[0]: "x@example.org", params[1]: "y@example.org"})
			if code(err) != protocol.CodeResolveFailed || failedParam(err) != param {
				t.Errorf("%s with %s: %v", params[0], params[1], err)
			}
		}
	}) {
		return
	}
	if !t.Run("a name alone is split into first and last, and a change of either remakes the name unless it was set by hand", func(t *testing.T) {
		anna := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"display_name": "Anna Maria Berg"}).Contact
		if anna.GivenName != "Anna Maria" || anna.FamilyName != "Berg" || anna.Name != "Anna Maria Berg" {
			t.Errorf("made %+v", anna)
		}
		cher := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"display_name": "Cher"}).Contact
		if cher.GivenName != "Cher" || cher.FamilyName != "" {
			t.Errorf("one word %+v", cher)
		}
		if ek := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": anna.ID, "family_name": "Ek"}).Contact; ek.Name != "Anna Maria Ek" {
			t.Errorf("a new last name %+v", ek)
		}
		if anne := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": anna.ID, "given_name": "Anne"}).Contact; anne.Name != "Anne Ek" {
			t.Errorf("a new first name %+v", anne)
		}
		bo := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"display_name": "Bo the plumber",
			"given_name": "Bo", "family_name": "Berg"}).Contact
		if bo.GivenName != "Bo" || bo.FamilyName != "Berg" || bo.Name != "Bo the plumber" {
			t.Errorf("made by hand %+v", bo)
		}
		if got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": bo.ID, "family_name": "Ek"}).Contact; got.Name != "Bo the plumber" {
			t.Errorf("a name set by hand became %q", got.Name)
		}
	}) {
		return
	}
	if !t.Run("the editor's save makes a contact with labelled lists and a photo, then edits the numbers alone keeping the rest", func(t *testing.T) {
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
			if strings.Contains(c, "Maja") {
				on = c
			}
		}
		if lower := strings.ToLower(on); !strings.Contains(lower, "type=home") || !strings.Contains(on, "Storgatan 1") || !strings.Contains(lower, "photo") {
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
	}) {
		return
	}
	if !t.Run("a save keeps what sync changed while the editor was open, only what the owner changed goes over it", func(t *testing.T) {
		id := f.idOf("Ann Ek")
		opened := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact
		f.carddav.PutCard(card("a", "Ann", "Ek", "ORG:Example AB", "TEL;TYPE=cell:031 11", "NOTE:From the server"), "a", f.book)
		f.env.Sync(t)
		saved := answer[contactscmd.ContactAnswer](f, "contacts.save", map[string]string{"id": id, "version": opened.Version,
			"phones": objects(t, []map[string]string{{"label": "cell", "value": "031 99", "origin": "0"}})}).Contact
		if saved.Note != "From the server" || len(saved.Phones) != 1 || saved.Phones[0].Value != "031 99" || saved.Phones[0].Origin != nil {
			t.Errorf("saved %+v", saved)
		}
		f.env.SendChanges(t)
	}) {
		return
	}
	if !t.Run("a change the server did not take shows on the contact, giving it up brings the server's version back and nothing waits", func(t *testing.T) {
		id := f.idOf("Cia Ek")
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
		f.carddav.FailWrites(0, 0)
		if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact; !got.ChangeFailed || got.Name != "Cia Own" {
			t.Fatalf("failed %+v", got)
		}
		if _, err := f.run("contacts.discard_failed", map[string]string{"id": id}); err != nil {
			t.Fatal(err)
		}
		if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": id}).Contact; got.ChangeFailed || got.Name != "Cia Ek" {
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
	}) {
		return
	}
	if !t.Run("a read-only book takes no contact and no change", func(t *testing.T) {
		if _, err := f.run("contacts.update", map[string]string{"id": f.idOf("Sam Shared"), "note": "x"}); code(err) != contactscmd.CodeNotEditable {
			t.Errorf("update: %v", err)
		}
		var ro string
		for _, b := range answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books {
			if b.ReadOnly {
				ro = b.ID
			}
		}
		if _, err := f.run("contacts.create", map[string]string{"book": ro, "given_name": "X"}); code(err) != contactscmd.CodeNotEditable {
			t.Errorf("create: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a delete takes the contact off the server, asking the owner by name under its account's rule", func(t *testing.T) {
		id := f.idOf("Cy Dahl")
		spec, resolved, err := f.registry.Resolve("contacts.delete", map[string]string{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		req := commands.Request{Params: resolved}
		if accounts, err := spec.Accounts(ctx, req); err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
			t.Errorf("accounts %v, %v", accounts, err)
		}
		if ask := spec.Confirm(req); !strings.Contains(ask.Text, "Cy Dahl") {
			t.Errorf("asked %q", ask.Text)
		}
		before := len(f.carddav.Cards(f.book))
		if _, err := f.run("contacts.delete", map[string]string{"id": id}); err != nil {
			t.Fatal(err)
		}
		if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "Cy Dahl"}).Contacts); len(got) != 0 {
			t.Errorf("still found %q", got)
		}
		if _, err := f.run("contacts.get", map[string]string{"id": id}); code(err) != protocol.CodeNotFound {
			t.Errorf("read after the delete: %v", err)
		}
		f.env.SendChanges(t)
		if n := len(f.carddav.Cards(f.book)); n != before-1 {
			t.Errorf("%d cards on the server, was %d", n, before)
		}
	}) {
		return
	}
	if !t.Run("a contact edit the server's newer card met is listed with both versions, kept as the owner's or as the server's", func(t *testing.T) {
		if got := f.conflicts(); len(got) != 0 {
			t.Fatalf("conflicts before %+v", got)
		}
		mine := f.idOf("Bo Berg")
		f.conflicted(mine, "b", "Bo", "Berg")
		got := f.conflicts()
		if len(got) != 1 || got[0].ID != mine || got[0].Server.Organization != "Theirs AB" || got[0].Mine.Organization != "Mine AB" {
			t.Fatalf("conflicts %+v", got)
		}
		if read := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": mine}).Contact; read.Organization != "Theirs AB" ||
			read.Conflict == nil || read.Conflict.Organization != "Mine AB" {
			t.Errorf("read %+v", read)
		}
		before := len(f.kicks.all())
		if _, err := f.run("contacts.resolve", map[string]string{"id": mine, "keep": "mine"}); err != nil {
			t.Fatal(err)
		}
		if got := f.kicks.all(); len(got) != before+1 || got[len(got)-1] != f.account.ID {
			t.Errorf("told %v", got)
		}
		f.env.SendChanges(t)
		if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "Mine AB") {
			t.Errorf("on the server %q", c)
		}
		if got := f.conflicts(); len(got) != 0 {
			t.Errorf("conflicts after %+v", got)
		}
		if _, err := f.run("contacts.resolve", map[string]string{"id": mine, "keep": "mine"}); code(err) != contactscmd.CodeNoConflict {
			t.Errorf("resolved twice: %v", err)
		}
		daniel := f.idOf("Daniel Berg")
		f.conflicted(daniel, "d1", "Daniel", "Berg")
		if _, err := f.run("contacts.resolve", map[string]string{"id": daniel, "keep": "theirs"}); err != nil {
			t.Fatal(err)
		}
		f.env.SendChanges(t)
		if c := f.carddav.Cards(f.book)["d1"]; !strings.Contains(c, "Theirs AB") {
			t.Errorf("on the server %q", c)
		}
		if got := f.conflicts(); len(got) != 0 {
			t.Errorf("conflicts after %+v", got)
		}
		if got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": daniel}).Contact; got.Organization != "Theirs AB" {
			t.Errorf("shown %+v", got)
		}
		if _, err := f.run("contacts.resolve", map[string]string{"id": "c999", "keep": "theirs"}); code(err) != protocol.CodeNotFound {
			t.Errorf("no such contact: %v", err)
		}
	}) {
		return
	}
	if !t.Run("only our own fields are trusted, never a name, address, phone, note or label of anyone's", func(t *testing.T) {
		deps := contactscmd.Deps{}
		others := []string{"name", "given_name", "family_name", "display_name", "organization", "title", "note", "emails", "phones",
			"addresses", "label", "value", "street", "locality"}
		for _, s := range slices.Concat(contactscmd.Read(deps), contactscmd.Change(deps), contactscmd.App(deps)) {
			for _, field := range s.Trusted {
				if slices.Contains(others, field) && (field != "name" || s.Name != "contacts.books") {
					t.Errorf("%s trusts %q", s.Name, field)
				}
			}
		}
	}) {
		return
	}
	t.Run("the command line reaches the contacts under one noun, with a contact's options read as a person says them", func(t *testing.T) {
		for name, path := range map[string]string{
			"contacts.search": "contacts", "contacts.get": "contacts show", "contacts.create": "contacts add",
			"contacts.update": "contacts edit", "contacts.delete": "contacts delete", "contacts.conflicts": "contacts conflicts",
			"contacts.resolve": "contacts resolve", "contacts.books": "contacts books",
		} {
			spec, ok := f.registry.Lookup(name)
			if !ok {
				t.Errorf("%s is not catalogued", name)
			} else if spec.CLIPath != path {
				t.Errorf("%s: path %q, want %q", name, spec.CLIPath, path)
			}
		}
		want := map[string]string{"given_name": "first-name", "family_name": "last-name", "display_name": "name",
			"title": "job-title", "organization": "company", "emails": "email", "phones": "phone"}
		for _, name := range []string{"contacts.create", "contacts.update"} {
			spec, _ := f.registry.Lookup(name)
			for wire, cli := range want {
				i := slices.IndexFunc(spec.Params, func(p protocol.Param) bool { return p.Name == wire })
				if i < 0 {
					t.Fatalf("%s has no %s", name, wire)
				}
				p := spec.Params[i]
				if p.CLIName != cli {
					t.Errorf("%s %s: --%s, want --%s", name, wire, p.CLIName, cli)
				}
				if (wire == "emails" || wire == "phones") != p.Repeat {
					t.Errorf("%s %s: repeat %v", name, wire, p.Repeat)
				}
			}
		}
		positional := map[string]string{"contacts.search": "query", "contacts.create": "display_name", "contacts.get": "id",
			"contacts.update": "id", "contacts.delete": "id", "contacts.resolve": "id"}
		for name, wire := range positional {
			spec, _ := f.registry.Lookup(name)
			i := slices.IndexFunc(spec.Params, func(p protocol.Param) bool { return p.Positional == 1 })
			if i < 0 || spec.Params[i].Name != wire {
				t.Errorf("%s: the first word is not %s", name, wire)
			}
		}
		create, _ := f.registry.Lookup("contacts.create")
		if i := slices.IndexFunc(create.Params, func(p protocol.Param) bool { return p.Name == "book" }); i < 0 || create.Params[i].Of != protocol.OfBook {
			t.Error("a new contact's book is not taken by name")
		}
		resolve, _ := f.registry.Lookup("contacts.resolve")
		if i := slices.IndexFunc(resolve.Params, func(p protocol.Param) bool { return p.Name == "keep" }); i < 0 || resolve.Params[i].CLIChoices["server"] != "theirs" {
			t.Error("--keep server is not the server's version")
		}
	})
}
