// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// GraphContactSyncTests: an OAuth account signed in to a fake token endpoint, its contacts on a
// fake Graph.

const graphProvider model.ProviderID = "example-oauth"

type graphClock struct{ offset atomic.Int64 }

func (c *graphClock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

type graphTokenProvider struct{ tokens *accounts.Tokens }

func (p graphTokenProvider) ID() model.ProviderID         { return graphProvider }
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

func (h *graphHarness) only() model.Contact {
	h.t.Helper()
	all := h.all()
	if len(all) == 0 {
		h.t.Fatal("no contact")
	}
	return all[0]
}

func TestGraphFoldersBecomeAddressBooks(t *testing.T) {
	h := withGraphContacts(t)
	family := h.graph.AddFolder("Family")
	h.must(h.syncer().Sync(h.ctx))
	books, err := h.store.AddressBooks(h.ctx, h.account.ID)
	h.must(err)
	var names, hrefs []string
	for _, b := range books {
		names, hrefs = append(names, b.Name), append(hrefs, b.Href)
		if b.IsReadOnly {
			t.Error("a read-only folder")
		}
	}
	if !slices.Equal(names, []string{"Contacts", "Family"}) || !slices.Equal(hrefs, []string{"me", "me/contactFolders/" + family}) {
		t.Errorf("books %v %v", names, hrefs)
	}
}

func TestGraphContactsArriveWithDetails(t *testing.T) {
	h := withGraphContacts(t)
	h.graph.Put(graphJSON(map[string]any{
		"givenName": "Maja", "surname": "Ek", "companyName": "Ek AB", "personalNotes": "Lund",
		"emailAddresses": []any{map[string]any{"address": "maja@example.org"}}, "mobilePhone": "+46 70 1",
		"businessPhones": []any{"+46 8 2"}, "homePhones": []any{"+46 8 3"},
		"homeAddress":     map[string]any{"street": "Storgatan 1", "city": "Lund"},
		"businessAddress": map[string]any{"city": "Malmö"}, "otherAddress": map[string]any{"countryOrRegion": "Sweden"},
	}), "")
	h.must(h.syncer().Sync(h.ctx))
	d := h.only().Details
	want := model.ContactDetails{GivenName: "Maja", FamilyName: "Ek", Organization: "Ek AB", Note: "Lund",
		Emails: []model.Labeled{{Label: "other", Value: "maja@example.org"}},
		Phones: []model.Labeled{{Label: "mobile", Value: "+46 70 1"}, {Label: "work", Value: "+46 8 2"}, {Label: "home", Value: "+46 8 3"}},
		Addresses: []model.PostalAddress{{Label: "home", Street: "Storgatan 1", Locality: "Lund"}, {Label: "work", Locality: "Malmö"},
			{Label: "other", Country: "Sweden"}}}
	if !d.Equal(want) {
		t.Errorf("details %+v", d)
	}
	found, err := h.store.ContactsWithEmail(h.ctx, "maja@example.org")
	h.must(err)
	if len(found) != 1 {
		t.Errorf("%d by address", len(found))
	}
}

func TestGraphChangedETagIsFetchedAgain(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.Edit(id, "surname", "Björk")
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Bo Björk"}) {
		t.Errorf("names %v", got)
	}
}

func TestGraphContactGoneFromTheListingIsRemoved(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"displayName": "Gone Soon"}), "")
	h.graph.Put(graphJSON(map[string]any{"displayName": "Stays"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.Remove(id)
	h.must(s.Sync(h.ctx))
	if got := h.names(); !slices.Equal(got, []string{"Stays"}) {
		t.Errorf("names %v", got)
	}
}

func TestGraphContactWithAnUnsentChangeIsKept(t *testing.T) {
	h := withGraphContacts(t)
	id := h.graph.Put(graphJSON(map[string]any{"givenName": "Bo", "surname": "Berg"}), "")
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.must(h.store.UpdateContact(h.ctx, h.only().ID, model.ContactDetails{GivenName: "Bo", FamilyName: "Own"}))
	h.graph.Remove(id)
	h.graph.FailNext(503)
	_ = s.Sync(h.ctx)
	if got := h.names(); !slices.Equal(got, []string{"Bo Own"}) {
		t.Errorf("names %v", got)
	}
}

// A Graph 401 with IMAP fine renews the Graph token only (graph401WithIMAPFineRenewsGraphOnly).
func TestAGraph401RenewsTheGraphTokenOnly(t *testing.T) {
	h := withGraphContacts(t)
	mail, err := h.tokens.AccessToken(h.ctx, h.account, accounts.ResourceMail)
	h.must(err)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	before := h.oauth.Requests()
	h.clock.offset.Store(int64(120 * time.Second))
	h.graph.FailNext(401)
	h.must(s.Sync(h.ctx))
	if h.oauth.Requests() != before+1 {
		t.Errorf("%d renewals", h.oauth.Requests()-before)
	}
	again, err := h.tokens.AccessToken(h.ctx, h.account, accounts.ResourceMail)
	if err != nil || again.Reveal() != mail.Reveal() {
		t.Error("the mail token moved")
	}
}

// secondGraph401IsSignInAgain
func TestASecondGraph401NeedsSignIn(t *testing.T) {
	h := withGraphContacts(t)
	h.graph.SetAcceptedTokens([]string{})
	err := h.syncer().Sync(h.ctx)
	if !errors.Is(err, &SyncError{Kind: KindNeedsSignIn}) {
		t.Fatalf("err = %v", err)
	}
}

// An account whose contacts are not over Graph is left alone (passwordAccountIsLeftAlone).
func TestAGraphSyncerLeavesAnAccountNotOverGraphAlone(t *testing.T) {
	h := withGraphContacts(t)
	plain := h.account
	plain.Auth, plain.CalendarVia, plain.ContactsVia = model.AuthPassword, model.CalendarViaCalDAV, model.ContactsViaCardDAV
	h.must(h.syncerOf(plain).Sync(h.ctx))
	if n := len(h.graph.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

func TestGraphMappingRoundTrips(t *testing.T) {
	d := model.ContactDetails{GivenName: "Maja", FamilyName: "Ek", DisplayName: "Maja Ek", Organization: "Ek AB", Note: "Note",
		Emails: []model.Labeled{{Label: "other", Value: "a@example.org"}, {Label: "other", Value: "b@example.org"}},
		Phones: []model.Labeled{{Label: "mobile", Value: "1"}, {Label: "work", Value: "2"}, {Label: "work", Value: "3"}, {Label: "home", Value: "4"}},
		Addresses: []model.PostalAddress{{Label: "home", Street: "S", Locality: "L", Region: "R", PostalCode: "P", Country: "C"},
			{Label: "work", Locality: "W"}}}
	if got := GraphDetails(GraphFields(d)); !got.Equal(d) {
		t.Errorf("round trip %+v", got)
	}
}

// What the editor gives past Graph's slots: a second mobile and other labels are work numbers,
// a fourth address and a second of a label are dropped, an unknown label is other.
func TestGraphFieldsFoldWhatGraphCannotHold(t *testing.T) {
	f := GraphFields(model.ContactDetails{
		Emails: []model.Labeled{{Value: "a@example.org"}, {Value: ""}, {Value: "b@example.org"}, {Value: "c@example.org"}, {Value: "d@example.org"}},
		Phones: []model.Labeled{{Label: "cell", Value: "1"}, {Label: "mobile", Value: "2"}, {Label: "fax", Value: "3"}, {Label: "home", Value: "4"}, {Label: "home"}},
		Addresses: []model.PostalAddress{{Label: "home", Locality: "A"}, {Label: "home", Locality: "B"}, {Label: "x", Locality: "C"},
			{Label: "y", Locality: "D"}, {Label: "work", Locality: "E"}}})
	if !slices.Equal(f.Emails, []string{"a@example.org", "b@example.org", "c@example.org"}) {
		t.Errorf("emails %v", f.Emails)
	}
	if f.MobilePhone != "1" || !slices.Equal(f.BusinessPhones, []string{"2", "3"}) || !slices.Equal(f.HomePhones, []string{"4"}) {
		t.Errorf("phones %q %v %v", f.MobilePhone, f.BusinessPhones, f.HomePhones)
	}
	if f.Home == nil || f.Home.City != "A" || f.Other == nil || f.Other.City != "C" || f.Business == nil || f.Business.City != "E" {
		t.Errorf("addresses %+v %+v %+v", f.Home, f.Other, f.Business)
	}
}

// A 401 whose renewal meets the token endpoint's own trouble is the network, not a sign-in
// (renewalTroubleAfterA401IsNotSignIn).
func TestRenewalTroubleAfterAGraph401IsNotSignIn(t *testing.T) {
	h := withGraphContacts(t)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.FailNext(401)
	for range lastingPost(503) {
		h.oauth.Script(httpserver.Response{Status: 503})
	}
	err := s.Sync(h.ctx)
	var se *SyncError
	if !errors.As(err, &se) || se.Code() != "graph.net" || !se.Retryable() {
		t.Fatalf("err = %v", err)
	}
}

// A Graph account's held server copy is its JSON: discarding a failed change reads it.
func TestTheServerVersionOfAGraphContactIsReadFromItsJSON(t *testing.T) {
	held := graphJSON(map[string]any{"id": "c1", "@odata.etag": `W/"1"`, "givenName": "Bo", "surname": "Berg",
		"emailAddresses": []any{map[string]any{"address": "bo@example.org"}}})
	d, photo, ok := ServerVersion(held)
	if !ok || photo != nil || d.FamilyName != "Berg" || len(d.Emails) != 1 {
		t.Errorf("%v %+v", ok, d)
	}
	if _, _, ok := ServerVersion([]byte(`{"id":"c1"}`)); ok {
		t.Error("JSON without an ETag read as a contact")
	}
	if _, ok := graph.FieldsOf([]byte(card("u", "Bo", "Berg", ""))); ok {
		t.Error("a vCard read as Graph JSON")
	}
}
