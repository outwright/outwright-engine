// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
)

// OAuthProvider is a provider whose accounts sign in in the browser.
type OAuthProvider interface {
	Provider
	// OAuth is the provider's registration. Its Redirect names the loopback host the registration
	// allows ("http://127.0.0.1" or "http://localhost"; "" is 127.0.0.1); the port is the sign-in's
	// listener's.
	OAuth() oauth.Client
	// Scopes is what a token for the resource is asked for with.
	Scopes(Resource) []string
	// Servers is where the provider's accounts are.
	Servers() Servers
}

// Servers is where an OAuth provider's accounts are: their mail servers, which protocols bring
// their mail (empty is IMAP), calendars and contacts (empty is CalDAV and CardDAV), and the
// provider's Graph ("https://…/v1.0/"; empty for none). An account keeps the mail type it was
// signed in with: a provider changing its MailVia changes no account kept.
type Servers struct {
	IMAP, SMTP  model.Endpoint
	MailVia     model.MailVia
	CalendarVia model.CalendarVia
	ContactsVia model.ContactsVia
	Graph       string
}

// mailVia is the mail type the servers give their accounts, IMAP when they give none.
func (s Servers) mailVia() model.MailVia {
	if s.MailVia == model.MailViaGraph {
		return model.MailViaGraph
	}
	return model.MailViaIMAP
}

// Why a sign-in kept nothing.
var (
	// ErrNoBrowser is a daemon with no browser to sign in in.
	ErrNoBrowser = errors.New("accounts: no browser to sign in in")
	// ErrNoAddress is a sign-in that did not say which address signed in.
	ErrNoAddress = errors.New("accounts: the sign-in named no address")
	// ErrAlreadyAdded is an address already added with another provider (such as the owner's own
	// server).
	ErrAlreadyAdded = errors.New("accounts: the address is already an account")
	// ErrOtherAccount is a sign-in again to an account as another address.
	ErrOtherAccount = errors.New("accounts: signed in as another account")
)

// SignIn signs in to an account of an OAuth provider in the owner's browser: the authorize URL
// with PKCE in the Browser, the redirect on a loopback listener, the code redeemed, the refresh
// token kept in Secrets and the access token held in memory. The account is the address that
// signed in (email is a hint for the sign-in page), on the provider's servers. An address already
// added with this provider is signed in again and kept as it is. When email names an account of
// this provider, the sign-in is that account's again: another address signing in is
// ErrOtherAccount, and nothing is kept. Nothing is kept unless every step succeeds; a sign-in
// cancelled, timed out (SignInTimeout) or refused keeps nothing, and a redirect with another state
// is turned away while the sign-in goes on waiting.
func (s *Service) SignIn(ctx context.Context, provider model.ProviderID, email string) (model.Account, error) {
	p, ok := s.Providers.Provider(provider)
	op, isOAuth := p.(OAuthProvider)
	if !ok || !isOAuth {
		return model.Account{}, ErrProviderUnavailable
	}
	if s.Browser == nil {
		return model.Account{}, ErrNoBrowser
	}
	sv := op.Servers()
	resource := ResourceMail
	if sv.mailVia() == model.MailViaGraph {
		resource = ResourceGraph
	}
	tokens, err := s.signInInBrowser(ctx, op, email, resource)
	if err != nil {
		return model.Account{}, err
	}
	if tokens.Identity == nil || !isAddress(tokens.Identity.Address) {
		return model.Account{}, ErrNoAddress
	}
	who := *tokens.Identity
	existing, err := s.Store.Accounts(ctx)
	if err != nil {
		return model.Account{}, err
	}
	for _, again := range existing {
		if again.Provider == provider && strings.EqualFold(again.Email, email) && !strings.EqualFold(again.Email, who.Address) {
			return model.Account{}, ErrOtherAccount
		}
	}
	for _, same := range existing {
		if !strings.EqualFold(same.Email, who.Address) {
			continue
		}
		if same.Provider != provider {
			return model.Account{}, ErrAlreadyAdded
		}
		if err := KeepSignIn(s.Secrets, same, tokens); err != nil {
			return model.Account{}, err
		}
		if who.Tenant != "" && who.Tenant != same.Tenant {
			// The tenant alone, in the account as it is: the sign-in took a while.
			if err := s.Store.SetAccountTenant(ctx, same.ID, who.Tenant); err != nil {
				return model.Account{}, err
			}
			same.Tenant = who.Tenant
		}
		// Push renewal's refusals and waits were the old sign-in's: push is made again at once.
		if err := s.Store.ForgetPushRetry(ctx, same.ID); err != nil {
			s.log().Warn("sign-in", "push_retry", "not forgotten", "err", err.Error())
		}
		hold(op, same.ID, resource, tokens)
		return same, nil
	}
	a := model.NewAccount(model.NewAccountID(), who.Address, sv.IMAP, sv.SMTP)
	a.DisplayName = who.Name
	if a.DisplayName == "" {
		a.DisplayName = who.Address
	}
	a.Auth = model.AuthOAuth
	a.Provider = provider
	a.Tenant = who.Tenant
	a.Signature, a.SignatureIsDefault = s.signatureForNew(ctx), true
	a.MailVia = sv.mailVia()
	if sv.CalendarVia != "" {
		a.CalendarVia = sv.CalendarVia
	}
	if sv.ContactsVia != "" {
		a.ContactsVia = sv.ContactsVia
	}
	a.SortOrder = len(existing)
	a.ColorIndex = len(existing) % model.Colors
	if err := a.Validate(); err != nil {
		return model.Account{}, err
	}
	if err := KeepSignIn(s.Secrets, a, tokens); err != nil {
		return model.Account{}, err
	}
	if err := s.Store.SaveAccount(ctx, a); err != nil {
		_ = s.Secrets.Remove(RefreshKey(a.ID))
		return model.Account{}, err
	}
	hold(op, a.ID, resource, tokens)
	return a, nil
}

// signInInBrowser is the browser's part: the listener, the page, the redirect, the exchange of the
// code for a token for the resource, with the id token that names who signed in.
func (s *Service) signInInBrowser(ctx context.Context, op OAuthProvider, email string, resource Resource) (oauth.Tokens, error) {
	client := op.OAuth()
	host, err := loopbackHost(client.Redirect)
	if err != nil {
		return oauth.Tokens{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := oauth.NewRequest()
	redirect, wait, err := oauth.Loopback(ctx, r.State, oauth.LoopbackOptions{Host: host, Timeout: s.SignInTimeout})
	if err != nil {
		return oauth.Tokens{}, err
	}
	client.Redirect = redirect
	if err := s.Browser.Open(ctx, client.AuthorizeURL(r.State, r.Verifier, email)); err != nil {
		cancel()
		_, _ = wait(ctx)
		return oauth.Tokens{}, fmt.Errorf("accounts: opening the browser: %w", err)
	}
	if opened, ok := ctx.Value(browserOpenedKey{}).(func(string)); ok {
		host := "the sign-in page"
		if u, err := url.Parse(client.Authorize); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		opened(host)
	}
	// The owner is on the provider's page (or in an authenticator app) until the redirect comes.
	back := func() {}
	if waiting, ok := ctx.Value(ownerWaitingKey{}).(func() func()); ok {
		back = waiting()
	}
	code, err := wait(ctx)
	back()
	if err != nil {
		return oauth.Tokens{}, err
	}
	return client.Exchange(ctx, code, r.Verifier, exchangeScopes(op, resource))
}

// exchangeScopes is what the sign-in's code is redeemed for: the resource's scopes, and for any
// but mail (whose scopes carry them) the id token's, openid and email.
func exchangeScopes(op OAuthProvider, resource Resource) []string {
	scopes := op.Scopes(resource)
	if resource == ResourceMail {
		return scopes
	}
	for _, idToken := range []string{"openid", "email"} {
		if !slices.Contains(scopes, idToken) {
			scopes = append(slices.Clone(scopes), idToken)
		}
	}
	return scopes
}

// browserOpenedKey carries WithBrowserOpened's function.
type browserOpenedKey struct{}

// WithBrowserOpened is ctx with a function SignIn calls once the browser shows the sign-in page,
// given the page's host alone: its address carries the sign-in's state, which no one is told.
func WithBrowserOpened(ctx context.Context, opened func(host string)) context.Context {
	return context.WithValue(ctx, browserOpenedKey{}, opened)
}

// ownerWaitingKey carries WithOwnerWaiting's function.
type ownerWaitingKey struct{}

// WithOwnerWaiting is ctx with a function SignIn calls while it waits for the owner in the browser:
// it marks the sign-in waiting on the owner and answers the function that marks it going on again.
func WithOwnerWaiting(ctx context.Context, waiting func() (back func())) context.Context {
	return context.WithValue(ctx, ownerWaitingKey{}, waiting)
}

// SignInProblem is why a sign-in failed, in words that carry nothing of the sign-in (no token,
// code, state, URL or server text), and whether the owner declined it on the provider's page; ""
// for a failure that is not the sign-in's own.
func SignInProblem(err error) (text string, declined bool) {
	if errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "access_denied"}) {
		return "the sign-in was declined", true
	}
	var oe *oauth.Error
	if errors.As(err, &oe) {
		return oe.Error(), false
	}
	return "", false
}

// NeedsApproval is a sign-in the provider refused until the owner's organisation approves the
// app (consent_required, unauthorized_client).
func NeedsApproval(err error) bool {
	return errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "consent_required"}) ||
		errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "unauthorized_client"})
}

// Unreachable is a sign-in whose provider could not be reached.
func Unreachable(err error) bool { return errors.Is(err, oauth.ErrTransport) }

// loopbackHost is the host a registration's loopback redirect names.
func loopbackHost(redirect string) (string, error) {
	if redirect == "" {
		return "", nil
	}
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "http" {
		return "", oauth.ErrMalformed
	}
	return u.Hostname(), nil
}

// hold gives the provider's token source the sign-in's access token for the resource it was
// redeemed for, so the first sync needs no renewal.
func hold(op OAuthProvider, id model.AccountID, r Resource, t oauth.Tokens) {
	if h, ok := op.Tokens().(interface {
		Hold(model.AccountID, Resource, oauth.Tokens)
	}); ok {
		h.Hold(id, r, t)
	}
}

// isAddress is one @ with something on each side, and no white space.
func isAddress(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at == strings.LastIndexByte(s, '@') && at < len(s)-1 && !strings.ContainsFunc(s, unicode.IsSpace)
}
