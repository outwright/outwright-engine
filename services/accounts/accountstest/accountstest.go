// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package accountstest registers a provider whose accounts sign in in a fake browser, for the
// tests of the layers that may not name OAuth or the platform themselves (the commands). Nothing
// in the product imports it.
package accountstest

import (
	"context"
	"strings"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// Browser is the fake browser the sign-ins go through.
type Browser = fake.Browser

// Options is the provider: its id, its authorization server, where its accounts' mail is and how
// it comes (empty is IMAP), its Graph ("" for none), and the domain whose addresses it claims.
type Options struct {
	ID                         model.ProviderID
	Authorize, Token, ClientID string
	IMAP, SMTP                 model.Endpoint
	MailVia                    model.MailVia
	Graph                      string
	Domain                     string
}

// Provider is an OAuth provider for tests.
type Provider struct {
	o      Options
	client oauth.Client
	tokens *accounts.Tokens
}

var (
	_ accounts.OAuthProvider = (*Provider)(nil)
	_ accounts.Claimer       = (*Provider)(nil)
)

// New is the provider, its refresh tokens in secrets, for a composition to register itself.
func New(secrets platform.Secrets, o Options) *Provider {
	p := &Provider{o: o, client: oauth.Client{Authorize: o.Authorize, Token: o.Token, ClientID: o.ClientID, Scopes: []string{"mail"}}}
	p.tokens = &accounts.Tokens{Secrets: secrets, Refresher: accounts.OAuthRefresher{Client: p.client, Scopes: p.Scopes}}
	return p
}

// Register registers the provider with the service, its refresh tokens in secrets, and gives the
// service a fake browser that follows every page it is shown.
func Register(s *accounts.Service, secrets platform.Secrets, o Options) (*Provider, *Browser) {
	p := New(secrets, o)
	s.Providers.Register(p)
	b := &Browser{Visit: true}
	s.Browser = b
	return p, b
}

// ID is the provider's id.
func (p *Provider) ID() model.ProviderID { return p.o.ID }

// Tokens keeps its accounts' tokens.
func (p *Provider) Tokens() accounts.TokenSource { return p.tokens }

// OAuth is its registration at the authorization server.
func (p *Provider) OAuth() oauth.Client { return p.client }

// Scopes is what every token is asked for with; it has no SMTP submission beside its mail.
func (p *Provider) Scopes(r accounts.Resource) []string {
	if r == accounts.ResourceSubmission {
		return nil
	}
	return []string{"mail", "offline_access"}
}

// Servers is its accounts' mail servers, how their mail comes, and its Graph.
func (p *Provider) Servers() accounts.Servers {
	return accounts.Servers{IMAP: p.o.IMAP, SMTP: p.o.SMTP, MailVia: p.o.MailVia, Graph: p.o.Graph}
}

// Knows is the addresses at the provider's domain.
func (p *Provider) Knows(email string) bool {
	return strings.HasSuffix(strings.ToLower(email), "@"+p.o.Domain)
}

// Claims is Knows: the provider has no other addresses.
func (p *Provider) Claims(_ context.Context, _ doh.Resolver, email string) bool {
	return p.Knows(email)
}

// DropHeld forgets the account's mail access token held in memory, as one the server refused: the
// next use renews it with the refresh token.
func (p *Provider) DropHeld(ctx context.Context, a model.Account) error {
	held, err := p.tokens.AccessToken(ctx, a, accounts.ResourceMail)
	if err != nil {
		return err
	}
	p.tokens.Invalidate(a.ID, accounts.ResourceMail, held)
	return nil
}

// MXProvider is a provider that knows no domain of its own: it claims an address only where the
// domain's mail goes to it, which takes a lookup of the domain (and claims none here).
type MXProvider struct{}

// ID is "mx-test".
func (MXProvider) ID() model.ProviderID { return "mx-test" }

// Tokens is nil.
func (MXProvider) Tokens() accounts.TokenSource { return nil }

// Knows is false: no domain is known without a lookup.
func (MXProvider) Knows(string) bool { return false }

// Claims looks the domain's mail exchangers up, and claims nothing.
func (MXProvider) Claims(ctx context.Context, r doh.Resolver, email string) bool {
	if d, ok := accounts.Domain(email); ok {
		_, _ = r.MX(ctx, d)
	}
	return false
}
