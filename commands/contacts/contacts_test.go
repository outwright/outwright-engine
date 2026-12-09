// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	f := &fixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		carddav: davserver.StartCardDAV(t, davserver.Options{}), kicks: &kicks{}}
	f.book = f.carddav.AddBook("Contacts", false)
	f.env = mailtest.NewWith(t, mailtest.Options{DAV: true})
	f.registry = commands.NewRegistry()
	deps := contactscmd.Deps{DAV: f.env.DAV, Mail: f.kicks}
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

// A search finds contacts by name, address or phone; none is every contact, in order.
func TestContactsAreSearched(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+46 70 123 45 67"), "b", f.book)
	f.carddav.PutCard(card("a", "Ann", "Ek", "ORG:Example AB"), "a", f.book)
	f.connect()
	if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", nil).Contacts); !slices.Equal(got, []string{"Ann Ek", "Bo Berg"}) {
		t.Errorf("all %q", got)
	}
	for query, want := range map[string]string{"bo@example": "Bo Berg", "1234567": "Bo Berg", "example ab": "Ann Ek"} {
		found := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": query}).Contacts
		if got := names(found); !slices.Equal(got, []string{want}) {
			t.Errorf("%q found %q", query, got)
		}
	}
	bo := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "Bo"}).Contacts
	if len(bo) != 1 || bo[0].Account != string(f.account.ID) || len(bo[0].Emails) != 1 || bo[0].Emails[0].Value != "bo@example.org" {
		t.Errorf("Bo %+v", bo)
	}
	if _, err := model.ParseContactID(bo[0].ID); err != nil {
		t.Errorf("id %q", bo[0].ID)
	}
}

// A contact is read with all its details.
func TestAContactIsRead(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "TITLE:Buyer", "NOTE:Met at the fair.", "ADR;TYPE=work:;;Storgatan 1;Lund;;222 22;Sweden"), "b", f.book)
	f.connect()
	got := answer[contactscmd.ContactAnswer](f, "contacts.get", map[string]string{"id": f.idOf("Bo Berg")}).Contact
	if got.GivenName != "Bo" || got.FamilyName != "Berg" || got.Title != "Buyer" || got.Note != "Met at the fair." ||
		len(got.Addresses) != 1 || got.Addresses[0].Locality != "Lund" {
		t.Errorf("read %+v", got)
	}
	if _, err := f.run("contacts.get", map[string]string{"id": "c999"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such contact: %v", err)
	}
	if _, err := f.run("contacts.get", map[string]string{"id": "e1"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("an event's id: %v", err)
	}
}

// A contact made here is found at once and reaches the server; its account's queue is told.
func TestAContactMadeHereReachesTheServer(t *testing.T) {
	f := newFixture(t)
	f.connect()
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
	var on []string
	for _, c := range f.carddav.Cards(f.book) {
		on = append(on, c)
	}
	if len(on) != 1 || !strings.Contains(on[0], "cy.dahl@example.org") || !strings.Contains(on[0], "Dahl;Cy") {
		t.Errorf("on the server %q", on)
	}
	if _, err := f.run("contacts.create", map[string]string{"note": "nobody"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a contact with no name: %v", err)
	}
}

// An edit changes what is given and keeps the rest; a list given replaces the list.
func TestAnEditReachesTheServer(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+46 70 123 45 67"), "b", f.book)
	f.connect()
	got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": f.idOf("Bo Berg"), "organization": "Berg & Co",
		"phones": "+46 70 999 99 99"}).Contact
	if got.Organization != "Berg & Co" || len(got.Emails) != 1 || len(got.Phones) != 1 || got.Phones[0].Value != "+46 70 999 99 99" {
		t.Fatalf("edited %+v", got)
	}
	f.env.SendChanges(t)
	if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "Berg & Co") || !strings.Contains(c, "+46 70 999 99 99") ||
		strings.Contains(c, "123 45 67") || !strings.Contains(c, "bo@example.org") {
		t.Errorf("on the server %q", c)
	}
}

// A read-only address book takes no contact and no change.
func TestAReadOnlyBookIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	shared := f.carddav.AddBook("Shared", true)
	f.carddav.PutCard(card("s", "Sam", "Shared"), "s", shared)
	f.connect()
	if _, err := f.run("contacts.update", map[string]string{"id": f.idOf("Sam Shared"), "note": "x"}); code(err) != contactscmd.CodeNotEditable {
		t.Errorf("update: %v", err)
	}
	books := answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books
	var ro string
	for _, b := range books {
		if b.ReadOnly {
			ro = b.ID
		}
	}
	if _, err := f.run("contacts.create", map[string]string{"book": ro, "given_name": "X"}); code(err) != contactscmd.CodeNotEditable {
		t.Errorf("create: %v", err)
	}
}

// A delete takes the contact off the server; the owner is asked about it by name, and the gate
// applies its account's rule.
func TestADeleteTakesTheContactOffTheServer(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	spec, resolved, err := f.registry.Resolve("contacts.delete", map[string]string{"id": id})
	if err != nil {
		t.Fatal(err)
	}
	req := commands.Request{Params: resolved}
	if accounts, err := spec.Accounts(ctx, req); err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
		t.Errorf("accounts %v, %v", accounts, err)
	}
	if ask := spec.Confirm(req); !strings.Contains(ask.Text, "Bo Berg") {
		t.Errorf("asked %q", ask.Text)
	}
	if _, err := f.run("contacts.delete", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", nil).Contacts); len(got) != 0 {
		t.Errorf("still found %q", got)
	}
	if _, err := f.run("contacts.get", map[string]string{"id": id}); code(err) != protocol.CodeNotFound {
		t.Errorf("read after the delete: %v", err)
	}
	f.env.SendChanges(t)
	if n := len(f.carddav.Cards(f.book)); n != 0 {
		t.Errorf("%d cards on the server", n)
	}
}

// Only what is ours is trusted: no name, address, phone, note or label of anyone's. An address
// book's name is the owner's.
func TestOnlyOurFieldsAreTrusted(t *testing.T) {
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
}

// A list given keeps the label of an address or number already there; a new one has none.
func TestAnEditKeepsTheLabelsOfWhatStays(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+46 70 123 45 67"), "b", f.book)
	f.connect()
	got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": f.idOf("Bo Berg"),
		"emails": "BO@example.org, bo.berg@example.org", "phones": "+46 70 123 45 67"}).Contact
	if len(got.Emails) != 2 || got.Emails[0].Label == "" || got.Emails[1].Label != "" || len(got.Phones) != 1 || got.Phones[0].Label == "" {
		t.Fatalf("edited %+v", got)
	}
	f.env.SendChanges(t)
	if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(strings.ToLower(c), "type=work") || !strings.Contains(strings.ToLower(c), "type=cell") {
		t.Errorf("on the server %q", c)
	}
}

// Every contact is listed in pages that follow on without a gap or a repeat, a page's cursor sent
// back alone, and a search the same; the last page says no more.
func TestContactsComeInPages(t *testing.T) {
	f := newFixture(t)
	for i, given := range []string{"Ada", "Bea", "Cy", "Di", "Ed"} {
		f.carddav.PutCard(card(fmt.Sprint(i), given, "Berg"), fmt.Sprint(i), f.book)
	}
	f.carddav.PutCard(card("x", "Ann", "Ek"), "x", f.book)
	f.connect()
	pages := func(params map[string]string) []string {
		var got []string
		cursor := ""
		for n := 0; ; n++ {
			if n > 6 {
				t.Fatal("the pages never end")
			}
			spec, resolved, err := f.registry.Resolve("contacts.search", params)
			if err != nil {
				t.Fatal(err)
			}
			res, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor}, nobody{})
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, names(res.Payload.(contactscmd.SearchAnswer).Contacts)...)
			if res.Next == "" {
				return got
			}
			cursor, params = res.Next, nil
		}
	}
	if got := strings.Join(pages(map[string]string{"limit": "2"}), ","); got != "Ada Berg,Ann Ek,Bea Berg,Cy Berg,Di Berg,Ed Berg" {
		t.Errorf("every contact: %q", got)
	}
	if got := strings.Join(pages(map[string]string{"query": "berg", "limit": "2"}), ","); got != "Ada Berg,Bea Berg,Cy Berg,Di Berg,Ed Berg" {
		t.Errorf("a search: %q", got)
	}
	spec, resolved, _ := f.registry.Resolve("contacts.search", nil)
	if _, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: "garbage"}, nobody{}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a cursor no list gave: %v", err)
	}
}

// failedParam is the param a failure names.
func failedParam(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Param
	}
	return ""
}

// A search finds as a person looks: a number by any of its digits, in the order of the names
// shown, every page so; a book or an account limits it.
func TestContactsAreFoundAsAPersonLooks(t *testing.T) {
	f := newFixture(t)
	work := f.carddav.AddBook("Work", false)
	f.carddav.PutCard(card("d1", "Daniel", "Berg", "TEL;TYPE=cell:+46 8 555 12"), "d1", f.book)
	f.carddav.PutCard(card("d2", "Dan", "Berg", "TEL;TYPE=cell:0702320003"), "d2", f.book)
	f.carddav.PutCard(card("a", "Ann", "Ek"), "a", f.book)
	f.carddav.PutCard(card("d3", "Dan", "Berg", "EMAIL:dan@example.org"), "d3", work)
	f.connect()
	if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "070"}).Contacts); !slices.Equal(got, []string{"Dan Berg"}) {
		t.Errorf("070 found %q", got)
	}
	if got := names(answer[contactscmd.SearchAnswer](f, "contacts.search", nil).Contacts); !slices.Equal(got,
		[]string{"Ann Ek", "Dan Berg", "Dan Berg", "Daniel Berg"}) {
		t.Errorf("every contact %q", got)
	}
	var paged []string
	cursor := ""
	for n := 0; n < 5; n++ {
		spec, resolved, err := f.registry.Resolve("contacts.search", map[string]string{"query": "berg", "limit": "1"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor}, nobody{})
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, names(res.Payload.(contactscmd.SearchAnswer).Contacts)...)
		if cursor = res.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(paged, []string{"Dan Berg", "Dan Berg", "Daniel Berg"}) {
		t.Errorf("berg page by page %q", paged)
	}
	var workID string
	for _, b := range answer[contactscmd.BooksAnswer](f, "contacts.books", nil).Books {
		if b.Name == "Work" {
			workID = b.ID
		}
	}
	inWork := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"query": "dan", "book": workID}).Contacts
	if len(inWork) != 1 || inWork[0].Book != workID {
		t.Errorf("in Work %+v", inWork)
	}
	if got := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"account": string(f.account.ID)}).Contacts; len(got) != 4 {
		t.Errorf("in the account %q", names(got))
	}
	if got := answer[contactscmd.SearchAnswer](f, "contacts.search", map[string]string{"account": "nobody"}).Contacts; len(got) != 0 {
		t.Errorf("in no account %q", names(got))
	}
	if _, err := f.run("contacts.search", map[string]string{"book": "x"}); code(err) != protocol.CodeResolveFailed || failedParam(err) != "book" {
		t.Errorf("a book that is no id: %v", err)
	}
}

// A name alone is split into first and last name; a change of either makes the name shown again
// when it was made from them, and keeps one set by hand.
func TestANameAloneMakesFirstAndLastName(t *testing.T) {
	f := newFixture(t)
	f.connect()
	anna := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"display_name": "Anna Maria Berg"}).Contact
	if anna.GivenName != "Anna Maria" || anna.FamilyName != "Berg" || anna.Name != "Anna Maria Berg" {
		t.Errorf("made %+v", anna)
	}
	cher := answer[contactscmd.ContactAnswer](f, "contacts.create", map[string]string{"display_name": "Cher"}).Contact
	if cher.GivenName != "Cher" || cher.FamilyName != "" {
		t.Errorf("one word %+v", cher)
	}
	ek := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": anna.ID, "family_name": "Ek"}).Contact
	if ek.Name != "Anna Maria Ek" || ek.FamilyName != "Ek" {
		t.Errorf("a new last name %+v", ek)
	}
	anne := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": anna.ID, "given_name": "Anne"}).Contact
	if anne.Name != "Anne Ek" {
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
}

// One address or number is added or removed, the others kept; the whole list and one of it are
// not given together.
func TestOneAddressIsAddedOrRemoved(t *testing.T) {
	f := newFixture(t)
	f.carddav.PutCard(card("b", "Bo", "Berg", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+46 70 123 45 67"), "b", f.book)
	f.connect()
	id := f.idOf("Bo Berg")
	values := func(list []contactscmd.Labeled) []string {
		out := []string{}
		for _, l := range list {
			out = append(out, l.Value)
		}
		return out
	}
	got := answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id, "add_emails": "bo.berg@example.org, BO@example.org",
		"add_phones": "+46 8 123 456"}).Contact
	if !slices.Equal(values(got.Emails), []string{"bo@example.org", "bo.berg@example.org"}) || got.Emails[0].Label == "" ||
		!slices.Equal(values(got.Phones), []string{"+46 70 123 45 67", "+46 8 123 456"}) {
		t.Fatalf("added %+v", got)
	}
	got = answer[contactscmd.ContactAnswer](f, "contacts.update", map[string]string{"id": id, "remove_emails": "BO@example.org; nobody@example.org",
		"remove_phones": "+46 70 123 45 67"}).Contact
	if !slices.Equal(values(got.Emails), []string{"bo.berg@example.org"}) || !slices.Equal(values(got.Phones), []string{"+46 8 123 456"}) {
		t.Fatalf("removed %+v", got)
	}
	f.env.SendChanges(t)
	if c := f.carddav.Cards(f.book)["b"]; !strings.Contains(c, "bo.berg@example.org") || strings.Contains(c, "bo@example.org") || strings.Contains(c, "123 45 67") {
		t.Errorf("on the server %q", c)
	}
	for params, param := range map[[2]string]string{{"emails", "add_emails"}: "add_emails", {"emails", "remove_emails"}: "remove_emails",
		{"phones", "add_phones"}: "add_phones", {"phones", "remove_phones"}: "remove_phones"} {
		_, err := f.run("contacts.update", map[string]string{"id": id, params[0]: "x@example.org", params[1]: "y@example.org"})
		if code(err) != protocol.CodeResolveFailed || failedParam(err) != param {
			t.Errorf("%s with %s: %v", params[0], params[1], err)
		}
	}
}
