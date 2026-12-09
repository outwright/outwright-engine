// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

type stubProvider struct {
	id     model.ProviderID
	tokens accounts.TokenSource
}

func (s stubProvider) ID() model.ProviderID         { return s.id }
func (s stubProvider) Tokens() accounts.TokenSource { return s.tokens }

// Swift's providersGiveTheirTokensAndGraph, without Graph.
func TestProvidersAreKeptInOrderOnceEach(t *testing.T) {
	stub := stubProvider{id: "stub", tokens: fixedToken("t")}
	r := accounts.NewRegistry(accounts.Standard{}, stub, stubProvider{id: model.Standard, tokens: fixedToken("x")})
	if got := r.IDs(); !slices.Equal(got, []model.ProviderID{model.Standard, "stub"}) {
		t.Fatalf("IDs = %v", got)
	}
	own, ok := r.Provider(model.Standard)
	if !ok || own.Tokens() != nil {
		t.Errorf("the owner's own server renews tokens: %v", ok)
	}
	got, ok := r.Provider("stub")
	if !ok || got.Tokens() == nil {
		t.Fatal("the stub's tokens are gone")
	}
	if tok, err := got.Tokens().AccessToken(context.Background(), model.Account{ID: "a"}, accounts.ResourceMail); err != nil || tok.Reveal() != "t" {
		t.Errorf("token %v", err)
	}
	if _, ok := r.Provider("gone"); ok {
		t.Error("a provider never registered is found")
	}
}

// Swift's accountOfMissingProviderIsNotSynced: an account whose provider the build does not
// carry is kept, and is said not to be carried.
func TestAnAccountOfAMissingProviderIsKeptAndNotCarried(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	gone := h.account
	gone.Provider = "gone"
	if err := h.service.Store.SaveAccount(ctx, gone); err != nil {
		t.Fatal(err)
	}
	all := h.list(t)
	if len(all) != 1 || all[0].Provider != "gone" {
		t.Fatalf("accounts = %+v", all)
	}
	if h.service.Providers.Carries(all[0]) {
		t.Error("a missing provider is carried")
	}
	if !h.service.Providers.Carries(h.account) {
		t.Error("the owner's own server is not carried")
	}
}

func TestAddNeedsTheOwnServerProvider(t *testing.T) {
	h := newHarness(t)
	h.service.Providers = accounts.NewRegistry()
	if _, err := h.service.Add(context.Background(), h.request("secret")); err == nil {
		t.Fatal("an account was added without its provider")
	}
	if n := len(h.imap.SessionStarts()); n != 0 {
		t.Errorf("%d IMAP connections", n)
	}
}

// claimingProvider claims the addresses of one domain, after looking up its mail exchangers.
type claimingProvider struct {
	stubProvider
	domain string
}

func (claimingProvider) Knows(string) bool { return false }

func (c claimingProvider) Claims(ctx context.Context, r doh.Resolver, email string) bool {
	d, ok := accounts.Domain(email)
	if !ok {
		return false
	}
	_, _ = r.MX(ctx, d)
	return d == c.domain
}

// An address is asked of the build's providers first: one a provider claims is its, every other
// the owner's own server's.
func TestAnAddressAProviderClaimsIsItsAndEveryOtherTheOwnServers(t *testing.T) {
	resolver := &fakes.DoH{}
	s := &accounts.Service{DoH: resolver, Providers: accounts.NewRegistry(accounts.Standard{},
		stubProvider{id: "silent"}, claimingProvider{stubProvider{id: "stub"}, "claimed.example"})}
	ctx := context.Background()
	if got := s.ProviderFor(ctx, "jk@claimed.example"); got != "stub" {
		t.Errorf("a claimed address is %q's", got)
	}
	if got := s.ProviderFor(ctx, "jk@example.org"); got != model.Standard {
		t.Errorf("an unclaimed address is %q's", got)
	}
	if got := s.ProviderFor(ctx, "not an address"); got != model.Standard {
		t.Errorf("a non-address is %q's", got)
	}
	// Only the domains were looked up.
	if asked := resolver.Asked(); !slices.Equal(asked, []string{"claimed.example", "example.org"}) {
		t.Errorf("asked %v", asked)
	}
}

func TestTheOwnServersOwnerKeepsRecords(t *testing.T) {
	s := &accounts.Service{Providers: accounts.NewRegistry(accounts.Standard{})}
	if !s.OwnerKeepsRecords(model.Account{Provider: model.Standard}, "me@example.org") {
		t.Error("the own server's owner cannot keep a record")
	}
}

func TestAProviderThatDoesNotSayIsNo(t *testing.T) {
	s := &accounts.Service{Providers: accounts.NewRegistry(accounts.Standard{}, stubProvider{id: "stub"})}
	if s.OwnerKeepsRecords(model.Account{Provider: "stub"}, "me@example.org") {
		t.Error("a silent provider answered yes")
	}
	if s.OwnerKeepsRecords(model.Account{Provider: "missing"}, "me@example.org") {
		t.Error("a missing provider answered yes")
	}
}
