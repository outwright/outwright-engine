// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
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
	t       testing.TB
	ctx     context.Context
	server  *davserver.CardDAV
	store   *store.Store
	path    string
	service *accounts.Service
	account model.Account
}

func withContacts(t testing.TB, syncCollection, cardDAV bool) *harness {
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

func phones(c vcard.Card) []string {
	var out []string
	for _, p := range c.Fields().Phones {
		out = append(out, p.Value)
	}
	return out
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

// failingFirstPut is a syncer whose first PUT fails with err without reaching the server.
func (h *harness) failingFirstPut(err error) *Syncer {
	failed := false
	through := roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut && !failed {
			failed = true
			return nil, err
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	return NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, HTTP: &http.Client{Transport: through}})
}

// testClock is a clock the test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

const graphProvider model.ProviderID = "example-oauth"

type graphClock struct{ offset atomic.Int64 }

func (c *graphClock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

type graphTokenProvider struct{ tokens *accounts.Tokens }

func (p graphTokenProvider) ID() model.ProviderID { return graphProvider }

func (p graphTokenProvider) Tokens() accounts.TokenSource { return p.tokens }

type graphHarness struct {
	t       *testing.T
	ctx     context.Context
	graph   *graphserver.Server
	oauth   *oauthserver.Server
	tokens  *accounts.Tokens
	clock   *graphClock
	store   *store.Store
	service *accounts.Service
	account model.Account
}

func withGraphContacts(t *testing.T) *graphHarness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	o := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: o.Authorize, Token: o.Token, ClientID: o.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(context.Background(), o.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	if err != nil {
		t.Fatal(err)
	}
	secrets := &fake.Secrets{}
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"}
	a := model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)
	a.Auth, a.Provider, a.CalendarVia, a.ContactsVia = model.AuthOAuth, graphProvider, model.CalendarViaGraph, model.ContactsViaGraph
	h := &graphHarness{t: t, ctx: context.Background(), graph: graphserver.Start(t), oauth: o, clock: &graphClock{}, store: st, account: a}
	h.tokens = &accounts.Tokens{Secrets: secrets, Now: h.clock.now,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.service = &accounts.Service{Store: st, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{}, graphTokenProvider{tokens: h.tokens})}
	h.must(st.SaveAccount(h.ctx, a))
	h.must(accounts.KeepSignIn(secrets, a, signIn))
	h.tokens.Hold(a.ID, accounts.ResourceMail, signIn)
	return h
}

func (h *graphHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *graphHarness) syncer() *GraphSyncer {
	return h.syncerOf(h.account)
}

func (h *graphHarness) syncerOf(a model.Account) *GraphSyncer {
	return NewGraphSyncer(GraphConfig{Account: a, Store: h.store, Accounts: h.service, Base: h.graph.URL, Now: h.clock.now})
}

func graphJSON(object map[string]any) []byte {
	b, _ := json.Marshal(object)
	return b
}

func (h *graphHarness) all() []model.Contact {
	h.t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	return all
}

func (h *graphHarness) names() []string {
	var out []string
	for _, c := range h.all() {
		out = append(out, c.Details.Name())
	}
	slices.Sort(out)
	return out
}

func (h *graphHarness) serverContacts() []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, data := range h.graph.ContactsJSON("") {
		var m map[string]any
		h.must(json.Unmarshal(data, &m))
		out = append(out, m)
	}
	return out
}

func (h *graphHarness) defaultBook() model.AddressBookID {
	h.t.Helper()
	books, err := h.store.AddressBooks(h.ctx, h.account.ID)
	h.must(err)
	for _, b := range books {
		if b.Href == "me" {
			return b.ID
		}
	}
	h.t.Fatal("no default book")
	return 0
}

func (h *graphHarness) pendingCount() int {
	h.t.Helper()
	p, err := h.store.PendingContactChanges(h.ctx, h.account.ID)
	h.must(err)
	return len(p)
}

func (h *graphHarness) requests(method string) []graphserver.Request {
	var out []graphserver.Request
	for _, r := range h.graph.Requests() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

var ownPhoto = []byte{0xFF, 0xD8, 0xFF, 0xE0, 9}

// tinyJPEG is a real JPEG of 4 by 4 pixels: what is read as a photo must read as a picture.
func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 200, A: 255})
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// storeDone records a change as done with no ETag held (a contact the server gave none for).
func storeDone(href string, revision int) store.ContactDone {
	return store.ContactDone{Href: href, VCard: []byte{}, Revision: revision}
}

func sampleCard(t *testing.T) vcard.Card {
	t.Helper()
	text := strings.Join([]string{
		"BEGIN:VCARD", "VERSION:4.0", "FN:Bo Lind",
		"item1.EMAIL;TYPE=work:a@example.org", "item1.X-ABLabel:Jobb",
		"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
		"TEL;TYPE=cell:+461", "TEL;TYPE=home:+462",
		"ADR;TYPE=work:;;Storgatan 1;Lund;;22222;", "ADR;TYPE=home:;;Lillgatan 2;Malmö;;21111;",
		"END:VCARD", "",
	}, "\r\n")
	cards, err := vcard.Read([]byte(text))
	if err != nil || len(cards) == 0 {
		t.Fatalf("read: %v", err)
	}
	return cards[0]
}

func typeValues(card vcard.Card, name string) [][]string {
	var out [][]string
	for _, p := range card.Properties {
		if p.Name != name {
			continue
		}
		var values []string
		for _, param := range p.Params {
			values = append(values, param.Values...)
		}
		out = append(out, values)
	}
	return out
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
