// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/store"
)

// An own server's sign-in by OAuth (draft-ietf-mailmaint-oauth-public): the server's offer is
// found from its JMAP or DAV endpoints' protected-resource metadata (RFC 9728), or from a failing
// OAUTHBEARER on IMAP (RFC 7628); the client names itself by dynamic registration (RFC 7591), else
// by the build's Client ID Metadata Document; the account keeps its issuer, client id, scopes and
// resources, and its tokens are renewed against its own server.

// The scopes an own server's sign-in asks for (the profile's section 3.4).
const (
	scopeMail      = "urn:ietf:params:oauth:scope:mail"
	scopeCalendars = "urn:ietf:params:oauth:scope:calendars"
	scopeContacts  = "urn:ietf:params:oauth:scope:contacts"
	scopeOffline   = "offline_access"
)

const (
	// ownRedirect is the redirect a client is registered with: the loopback on any port (RFC 8252
	// section 7.3).
	ownRedirect = "http://127.0.0.1/"
	// maxIssuers bounds the authorization servers one resource's metadata is tried for.
	maxIssuers = 4
)

// ErrNoClientWay is an own server whose offer has neither dynamic registration nor a client
// document this build can name itself by.
var ErrNoClientWay = errors.New("accounts: the server offers no way for the app to name itself")

// errNotOwnServer is a sign-in by OAuth to an own server for an account that is not on one.
var errNotOwnServer = errors.New("accounts: the account is not on the owner's own server")

// OAuthOffer is an own server's usable offer of a sign-in by OAuth: its authorization server, the
// resources a token is for (RFC 8707: the JMAP and DAV URLs, the bare IMAP and SMTP host names),
// the scopes asked, and where the account's servers are.
type OAuthOffer struct {
	Server    oauth.ServerMetadata
	Resources []string
	Scopes    []string
	// Discovery, JMAP, CalDAV and CardDAV are where the account's servers are, as given to FindOAuth.
	Discovery             Discovery
	JMAP, CalDAV, CardDAV string
}

// UsesOAuthBearer is whether the account signs in to IMAP and SMTP by OAUTHBEARER (RFC 7628): an
// own-server account that signs in by OAuth, its authorization server kept. Every other OAuth
// account (Microsoft's, Gmail's, one whose provider is not named) uses XOAUTH2.
func UsesOAuthBearer(a model.Account) bool {
	return a.Provider == model.Standard && a.Auth == model.AuthOAuth && a.OAuth != nil
}

// FindOAuth is the address's servers' offer of a sign-in by OAuth: the protected-resource
// metadata of jmap, calDAV and cardDAV (those given; asked at once, taken in that order), else, only when probeIMAP, the
// openid-configuration a failing OAUTHBEARER on the IMAP server names. The first authorization
// server whose metadata is usable (S256, and dynamic registration or a client document this build
// has) is the offer's; false on anything short of one. The token's resources are the endpoints
// whose metadata names that server (or that a resource it names covers), each within the
// registrable domain of the endpoint asked, and the IMAP and SMTP hosts.
func (s *Service) FindOAuth(ctx context.Context, email string, d Discovery, jmap, calDAV, cardDAV string, probeIMAP bool) (OAuthOffer, bool) {
	if _, ok := Domain(strings.TrimSpace(email)); !ok {
		return OAuthOffer{}, false
	}
	offer := OAuthOffer{Discovery: d, JMAP: jmap, CalDAV: calDAV, CardDAV: cardDAV}
	found := false
	var named []string
	// The endpoints are asked at once; their answers are taken in order.
	endpoints := []string{jmap, calDAV, cardDAV}
	read := make([]*oauth.ResourceMetadata, len(endpoints))
	var wg sync.WaitGroup
	for i, endpoint := range endpoints {
		if endpoint == "" {
			continue
		}
		wg.Go(func() {
			if rm, err := oauth.ReadResourceMetadata(ctx, nil, endpoint); err == nil {
				read[i] = &rm
			}
		})
	}
	wg.Wait()
	for _, rm := range read {
		if rm == nil || ctx.Err() != nil {
			continue
		}
		for i, issuer := range rm.AuthorizationServers {
			if found || i == maxIssuers {
				break
			}
			offer.Server, found = s.usableServer(ctx, issuer)
		}
		if found && slices.Contains(rm.AuthorizationServers, offer.Server.Issuer) {
			named = append(named, resourcesNamed(*rm)...)
		}
	}
	if !found && probeIMAP && ctx.Err() == nil {
		if issuer, ok := s.probeIssuer(ctx, d.IMAP); ok {
			offer.Server, found = s.usableServer(ctx, issuer)
		}
	}
	if !found {
		return OAuthOffer{}, false
	}
	var calendars, contacts bool
	for _, e := range []struct {
		endpoint string
		side     *bool
	}{{jmap, nil}, {calDAV, &calendars}, {cardDAV, &contacts}} {
		r, ok := matchResource(e.endpoint, named)
		if !ok {
			continue
		}
		if !slices.Contains(offer.Resources, r) {
			offer.Resources = append(offer.Resources, r)
		}
		if e.side != nil {
			*e.side = true
		}
	}
	for _, h := range []string{d.IMAP.Host, d.SMTP.Host} {
		if h = normalizeHost(h); h != "" && !slices.Contains(offer.Resources, h) {
			offer.Resources = append(offer.Resources, h)
		}
	}
	offer.Scopes = ownScopes(offer.Server.Scopes, calendars, contacts)
	return offer, true
}

// usableServer is issuer's metadata when it is a usable offer for this build.
func (s *Service) usableServer(ctx context.Context, issuer string) (oauth.ServerMetadata, bool) {
	md, err := oauth.ReadServerMetadata(ctx, nil, issuer)
	if err != nil || !md.S256 {
		return oauth.ServerMetadata{}, false
	}
	if md.Registration == "" && (!md.ClientDocuments || s.ClientDocument == "") {
		return oauth.ServerMetadata{}, false
	}
	return md, true
}

// probeIssuer is the issuer the IMAP server's OAUTHBEARER failure names (RFC 7628 section
// 3.2.2): one sign-in that fails on purpose, so only ever asked for.
func (s *Service) probeIssuer(ctx context.Context, e model.Endpoint) (string, bool) {
	at, ok := Endpoint(e)
	if !ok {
		return "", false
	}
	c, err := imap.Connect(ctx, at, s.TLS)
	if err != nil {
		return "", false
	}
	failure, ok := c.ProbeOAuthBearer(ctx, e.Host, e.Port)
	c.Logout(ctx)
	if !ok {
		return "", false
	}
	conf, ok := oauth.OpenIDConfiguration(failure)
	if !ok {
		return "", false
	}
	for _, suffix := range []string{"/.well-known/openid-configuration", "/.well-known/oauth-authorization-server"} {
		if issuer, cut := strings.CutSuffix(conf, suffix); cut && issuer != "" {
			return issuer, true
		}
	}
	return "", false
}

// resourcesNamed are the resources the metadata names a token may go to: its own, and the
// protected resources it lists within its own registrable domain (the profile's section 3.6).
func resourcesNamed(rm oauth.ResourceMetadata) []string {
	out := []string{rm.Resource}
	for _, r := range rm.ProtectedResources {
		if sameSite(r, rm.Resource) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// sameSite is whether two URLs' hosts share a registrable domain; hosts with none (an address)
// must be the same.
func sameSite(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	ha, hb := normalizeHost(ua.Hostname()), normalizeHost(ub.Hostname())
	if ha == "" || hb == "" {
		return false
	}
	ra, errA := publicsuffix.EffectiveTLDPlusOne(ha)
	rb, errB := publicsuffix.EffectiveTLDPlusOne(hb)
	if errA != nil || errB != nil {
		return ha == hb
	}
	return ra == rb
}

// matchResource is the named resource that covers endpoint: the same scheme, host and port, and a
// path that is the endpoint's or a segment prefix of it, the longest such.
func matchResource(endpoint string, named []string) (string, bool) {
	if endpoint == "" {
		return "", false
	}
	e, err := url.Parse(endpoint)
	if err != nil {
		return "", false
	}
	best, bestLen := "", -1
	for _, r := range named {
		u, err := url.Parse(r)
		if err != nil || !strings.EqualFold(u.Scheme, e.Scheme) || !strings.EqualFold(u.Hostname(), e.Hostname()) || u.Port() != e.Port() {
			continue
		}
		if p := u.EscapedPath(); covers(p, e.EscapedPath()) && len(p) > bestLen {
			best, bestLen = r, len(p)
		}
	}
	return best, bestLen >= 0
}

// covers is whether the path prefix covers path, at a segment boundary.
func covers(prefix, path string) bool {
	if prefix == "" || prefix == "/" || prefix == path {
		return true
	}
	return strings.HasPrefix(path, prefix) && (strings.HasSuffix(prefix, "/") || path[len(prefix)] == '/')
}

// ownScopes are the scopes an own server's sign-in asks for: mail, calendars and contacts where
// the account has that side and the server lists them, and offline_access where listed.
func ownScopes(supported []string, calendars, contacts bool) []string {
	scopes := []string{scopeMail}
	if calendars && slices.Contains(supported, scopeCalendars) {
		scopes = append(scopes, scopeCalendars)
	}
	if contacts && slices.Contains(supported, scopeContacts) {
		scopes = append(scopes, scopeContacts)
	}
	if slices.Contains(supported, scopeOffline) {
		scopes = append(scopes, scopeOffline)
	}
	return scopes
}

// SignInOwn signs in to an own-server account by OAuth in the owner's browser, with the offer
// FindOAuth found: the client registered for the account (or the build's client document), PKCE,
// consent asked for the typed address, every resource named, and the redirect's issuer checked.
// The account kept is the typed address, provider Standard and auth OAuth, its user the token
// answer's username, its OAuth facts kept with it, and its refresh token in the secret store.
// With existing, it is that account's sign-in again: another username than its own is
// ErrOtherAccount, and nothing is kept; a password account switches to OAuth (switchToOAuth). An address already an account is ErrAlreadyAdded.
// Nothing is kept unless every step succeeds.
func (s *Service) SignInOwn(ctx context.Context, email string, offer OAuthOffer, existing *model.Account) (model.Account, error) {
	return s.SignInOwnWith(ctx, email, offer, existing, OwnChoices{})
}

// ErrNoDeviceGrant is an own server that does not offer the device authorization grant (RFC 8628)
// with dynamic registration: the owner signs in on this device instead.
var ErrNoDeviceGrant = errors.New("accounts: the server offers no sign-in approved on another device")

// SignInOwnByDevice signs this device in to existing, an own server's OAuth account brought here
// without its sign-in, by the device authorization grant (RFC 8628): it registers this device as a
// client of its own, starts the grant, hands approve the page and code for the owner to approve
// elsewhere, polls until the owner approved (after nil is time.After), and keeps the sign-in as a
// sign-in again does. ErrNoDeviceGrant when the server offers none; oauth.ErrDeviceDeclined and
// oauth.ErrDeviceExpired when the owner turned it down or let it run out.
func (s *Service) SignInOwnByDevice(ctx context.Context, existing model.Account, approve func(oauth.DeviceCode) error,
	after func(time.Duration) <-chan time.Time) (model.Account, error) {
	if !UsesOAuthBearer(existing) {
		return model.Account{}, errNotOwnServer
	}
	md, err := oauth.ReadServerMetadata(ctx, nil, existing.OAuth.Issuer)
	if err != nil {
		return model.Account{}, fmt.Errorf("%w: %w", ErrNoDeviceGrant, err)
	}
	if md.DeviceAuthorization == "" || md.Registration == "" {
		return model.Account{}, ErrNoDeviceGrant
	}
	server := *existing.OAuth
	server.Scopes, server.Resources = slices.Clone(server.Scopes), slices.Clone(server.Resources)
	// The other device's client is its own: this one registers as a client of its own.
	reg, err := oauth.RegisterWith(ctx, nil, md.Registration, server.Scopes, ownRedirect,
		[]string{"authorization_code", "refresh_token", oauth.DeviceGrantType})
	if err != nil {
		return model.Account{}, fmt.Errorf("accounts: registering with the server: %w", serverSignInErr(err, true))
	}
	server.ClientID, server.Registered = reg.ClientID, true
	dc, err := oauth.StartDevice(ctx, nil, md.DeviceAuthorization, server.ClientID, server.Scopes)
	if err != nil {
		return model.Account{}, serverSignInErr(err, true)
	}
	if err := approve(dc); err != nil {
		return model.Account{}, err
	}
	tokens, err := oauth.PollDevice(ctx, nil, md.Token, server.ClientID, dc, after)
	if err != nil {
		return model.Account{}, serverSignInErr(err, false)
	}
	ctx = Answered(ctx)
	if tokens.Scopes != nil {
		server.Scopes = slices.Clone(tokens.Scopes)
	}
	if !slices.Contains(server.Scopes, scopeMail) {
		return model.Account{}, &NotGrantedError{Sides: []string{SideMail}}
	}
	return s.signInOwnAgain(ctx, existing, server, tokens)
}

// OwnChoices are what the owner chose on Add account's form for a new own-server account that
// signs in by OAuth, as AddRequest takes them.
type OwnChoices struct {
	// CalDAV and CardDAV are the addresses the owner gave, kept as given; empty, the offer's.
	CalDAV, CardDAV string
	// NoCalendars and NoContacts: that side is off, its address kept for when it is turned on and
	// its scope not asked.
	NoCalendars, NoContacts bool
	// UseJMAP is the owner's Use JMAP, kept with the account; nil leaves it on.
	UseJMAP *bool
}

// SignInOwnWith is SignInOwn with the owner's choices for a new account (none for a sign-in again).
func (s *Service) SignInOwnWith(ctx context.Context, email string, offer OAuthOffer, existing *model.Account, choices OwnChoices) (model.Account, error) {
	email = strings.TrimSpace(email)
	if existing == nil {
		// A side switched off asks for no scope.
		offer.Scopes = slices.DeleteFunc(slices.Clone(offer.Scopes), func(scope string) bool {
			return (choices.NoCalendars && scope == scopeCalendars) || (choices.NoContacts && scope == scopeContacts)
		})
	}
	if _, ok := Domain(email); !ok || !isAddress(email) {
		return model.Account{}, ErrNoDomain
	}
	if s.Browser == nil {
		return model.Account{}, ErrNoBrowser
	}
	if existing != nil && existing.Provider != model.Standard {
		return model.Account{}, errNotOwnServer
	}
	all, err := s.Store.Accounts(ctx)
	if err != nil {
		return model.Account{}, err
	}
	if existing == nil && slices.ContainsFunc(all, func(a model.Account) bool { return strings.EqualFold(a.Email, email) }) {
		return model.Account{}, ErrAlreadyAdded
	}
	md := offer.Server
	server := model.OAuthServer{Issuer: md.Issuer, Resources: slices.Clone(offer.Resources), Scopes: slices.Clone(offer.Scopes)}
	if kept := reusableClient(existing, md, s.ClientDocument); kept != nil {
		server.ClientID, server.Registered = kept.ClientID, kept.Registered
	} else if md.Registration != "" {
		reg, err := oauth.Register(ctx, nil, md.Registration, offer.Scopes, ownRedirect)
		if err != nil {
			return model.Account{}, fmt.Errorf("accounts: registering with the server: %w", serverSignInErr(err, true))
		}
		server.ClientID, server.Registered = reg.ClientID, true
	} else if md.ClientDocuments && s.ClientDocument != "" {
		server.ClientID = s.ClientDocument
	} else {
		return model.Account{}, ErrNoClientWay
	}
	client := ownClient(md, server)
	tokens, err := s.signInWith(ctx, client, oauth.IssuerCheck{Issuer: md.Issuer, Required: md.IssuerInRedirect}, email, offer.Scopes)
	if err != nil {
		return model.Account{}, serverSignInErr(err, false)
	}
	ctx = Answered(ctx)
	// What was granted, not what was asked, is what a renewal may ask for again (RFC 6749 section
	// 6); without mail there is no account.
	server.Scopes = slices.Clone(tokens.Scopes)
	if !slices.Contains(server.Scopes, scopeMail) {
		return model.Account{}, &NotGrantedError{Sides: []string{SideMail}}
	}
	if existing != nil && existing.Auth != model.AuthOAuth {
		return s.switchToOAuth(ctx, *existing, server, tokens)
	}
	if existing != nil {
		return s.signInOwnAgain(ctx, *existing, server, tokens)
	}
	a := model.NewAccount(model.NewAccountID(), email, offer.Discovery.IMAP, offer.Discovery.SMTP)
	a.User = tokens.Username
	a.DisplayName = email
	if tokens.Identity != nil && tokens.Identity.Name != "" {
		a.DisplayName = tokens.Identity.Name
	}
	a.Auth, a.Provider, a.OAuth = model.AuthOAuth, model.Standard, &server
	domain, _ := Domain(email)
	for _, side := range []struct {
		address, given       string
		scope                string
		off                  bool
		confirmed, unconfirm *string
		offSet               *bool
	}{
		{offer.CalDAV, choices.CalDAV, scopeCalendars, choices.NoCalendars, &a.CalDAV, &a.CalDAVUnconfirmed, &a.CalDAVOff},
		{offer.CardDAV, choices.CardDAV, scopeContacts, choices.NoContacts, &a.CardDAV, &a.CardDAVUnconfirmed, &a.CardDAVOff},
	} {
		address := cmp.Or(side.given, side.address)
		if side.off {
			// Off from the start, as Add account's switch keeps it: the address for when it is on.
			*side.confirmed, *side.offSet = address, true
			continue
		}
		// A side whose scope the owner turned down is left unset, as one with no address.
		if address == "" || !slices.Contains(server.Scopes, side.scope) {
			continue
		}
		if side.given != "" || davTrusted(davHost(address), domain, a) {
			*side.confirmed = address
		} else {
			*side.unconfirm = address
		}
	}
	a.Signature, a.SignatureIsDefault = s.signatureForNew(ctx), true
	a.SortOrder = len(all)
	a.ColorIndex = len(all) % model.Colors
	if err := a.Validate(); err != nil {
		return model.Account{}, err
	}
	if err := KeepSignIn(s.Secrets, a, tokens); err != nil {
		return model.Account{}, err
	}
	if err := s.Store.SaveAccountWith(ctx, a, AddRequest{UseJMAP: choices.UseJMAP}.settings()); err != nil {
		_ = s.Secrets.Remove(RefreshKey(a.ID))
		return model.Account{}, err
	}
	s.holdOwn(a.ID, tokens)
	return a, nil
}

// signInOwnAgain keeps a sign-in again to an own-server account: the same user, or the first one
// named when the account had none. A username that differs from the account's other than in case
// (a switched account keeps its password-era user name) is the same mailbox when its servers take
// the new token as the account's user, else ErrOtherAccount. The refresh token is kept before the
// account names its new client, and put back as it was when the account cannot be changed.
func (s *Service) signInOwnAgain(ctx context.Context, existing model.Account, server model.OAuthServer, tokens oauth.Tokens) (model.Account, error) {
	if tokens.Refresh.IsZero() {
		return model.Account{}, oauth.ErrMalformed
	}
	if existing.User != "" && tokens.Username != "" && !strings.EqualFold(tokens.Username, existing.User) {
		signedIn := existing
		signedIn.OAuth = &server
		if err := Check(ctx, signedIn, Credential{AccessToken: tokens.Access, Bearer: true}, s.TLS); err != nil {
			if unreachable(err) {
				return model.Account{}, fmt.Errorf("%w: %w", ErrServerUnreachable, err)
			}
			return model.Account{}, ErrOtherAccount
		}
	}
	user := existing.User
	if user == "" {
		user = tokens.Username
	}
	previous, had, err := s.Secrets.Get(RefreshKey(existing.ID))
	if err != nil {
		return model.Account{}, fmt.Errorf("accounts: reading the refresh token: %w", err)
	}
	if err := KeepSignIn(s.Secrets, existing, tokens); err != nil {
		return model.Account{}, err
	}
	var kept model.Account
	err = s.Store.ChangeAccount(ctx, existing.ID, func(a model.Account) (model.Account, error) {
		// Gone back to a password, or its user changed, meanwhile: the sign-in is not this account's.
		if a.Auth != model.AuthOAuth || !strings.EqualFold(a.User, existing.User) {
			return a, ErrChangedMeanwhile
		}
		a.User = user
		a.OAuth = &server
		kept = a
		return a, nil
	})
	if err != nil {
		// The account still names its old client: the token kept for it goes back.
		if had {
			_ = s.Secrets.Set(RefreshKey(existing.ID), previous)
		} else {
			_ = s.Secrets.Remove(RefreshKey(existing.ID))
		}
		if errors.Is(err, store.ErrNoSuchAccount) {
			return model.Account{}, ErrNoSuchAccount
		}
		return model.Account{}, err
	}
	s.holdOwn(kept.ID, tokens)
	return kept, nil
}

// reusableClient is the existing account's client when a sign-in again may use it: on the same
// issuer, registered while the server still registers, or the build's client document.
func reusableClient(existing *model.Account, md oauth.ServerMetadata, document string) *model.OAuthServer {
	if existing == nil || existing.OAuth == nil || existing.OAuth.ClientID == "" || existing.OAuth.Issuer != md.Issuer {
		return nil
	}
	o := existing.OAuth
	if (o.Registered && md.Registration != "") || (!o.Registered && md.ClientDocuments && o.ClientID == document) {
		return o
	}
	return nil
}

// ownClient is the OAuth client for an own server's account.
func ownClient(md oauth.ServerMetadata, server model.OAuthServer) oauth.Client {
	return oauth.Client{Authorize: md.Authorize, Token: md.Token, ClientID: server.ClientID, Scopes: slices.Clone(server.Scopes),
		Resources: slices.Clone(server.Resources), Prompt: "consent"}
}

// holdOwn gives the standard provider's token source the sign-in's access token.
func (s *Service) holdOwn(id model.AccountID, tokens oauth.Tokens) {
	p, ok := s.Providers.Provider(model.Standard)
	if !ok {
		return
	}
	if h, ok := p.Tokens().(interface {
		Hold(model.AccountID, Resource, oauth.Tokens)
	}); ok {
		h.Hold(id, ResourceMail, tokens)
	}
}

// NewStandard is the standard provider whose own-server OAuth accounts' tokens are renewed
// against their own servers, the refresh tokens in secrets; a registered client the server no
// longer knows is let go from the account in db.
func NewStandard(secrets platform.Secrets, db *store.Store) Standard {
	o := &ownTokens{store: db, servers: map[string]oauth.ServerMetadata{}}
	o.tokens = &Tokens{Secrets: secrets, ForAccount: o.refresher}
	return Standard{own: o}
}

// ownTokens renews own-server accounts' tokens: each account's refresher is its own server's
// token endpoint (read from its metadata once a run) and its own client.
type ownTokens struct {
	tokens *Tokens
	store  *store.Store

	mu      sync.Mutex
	servers map[string]oauth.ServerMetadata
}

// refresher is the account's as kept now: its server's token endpoint, its client id, its scopes
// and resources. The copy asked with may be from before a sign-in again named a new client (a
// syncer not yet told), whose refresh token is the one kept.
func (o *ownTokens) refresher(ctx context.Context, a model.Account) (Refresher, error) {
	if o.store != nil {
		current, err := o.store.Account(ctx, a.ID)
		switch {
		case errors.Is(err, store.ErrNoSuchAccount):
			return nil, ErrNeedsSignIn
		case err != nil:
			return nil, err
		}
		a = current
	}
	if !UsesOAuthBearer(a) || a.OAuth == nil || a.OAuth.ClientID == "" {
		return nil, ErrNeedsSignIn
	}
	md, err := o.server(ctx, a.OAuth.Issuer, false)
	if err != nil {
		return nil, err
	}
	return ownRefresher{owner: o, account: a, client: ownClient(md, *a.OAuth)}, nil
}

// server is issuer's metadata, read once a run, or again when fresh (a renewal that failed as at
// an endpoint that moved).
func (o *ownTokens) server(ctx context.Context, issuer string, fresh bool) (oauth.ServerMetadata, error) {
	o.mu.Lock()
	md, ok := o.servers[issuer]
	o.mu.Unlock()
	if ok && !fresh {
		return md, nil
	}
	md, err := oauth.ReadServerMetadata(ctx, nil, issuer)
	if err != nil {
		return oauth.ServerMetadata{}, fmt.Errorf("accounts: reading the server's sign-in: %w", err)
	}
	o.mu.Lock()
	o.servers[issuer] = md
	o.mu.Unlock()
	return md, nil
}

// clientGone lets go of the account's registered client the server refused, so its next sign-in
// registers anew.
func (o *ownTokens) clientGone(ctx context.Context, id model.AccountID, clientID string) {
	if o.store == nil {
		return
	}
	_ = o.store.ChangeAccount(ctx, id, func(a model.Account) (model.Account, error) {
		if a.OAuth != nil && a.OAuth.ClientID == clientID {
			server := *a.OAuth
			server.ClientID = ""
			a.OAuth = &server
		}
		return a, nil
	})
}

// ownRefresher renews one own-server account's token.
type ownRefresher struct {
	owner   *ownTokens
	account model.Account
	client  oauth.Client
}

// Refresh redeems the refresh token for the account's scopes and resources: one token for all of
// them. A token endpoint that fails as one that moved (unreachable, or an HTTP error with no
// OAuth error) is looked up again in the server's metadata, and the renewal made there once when
// it moved. A client the server refuses (invalid_client) needs the owner to sign in again, as for a
// refused refresh token; a registered one is let go first, so that sign-in registers anew.
func (r ownRefresher) Refresh(ctx context.Context, refresh model.Secret, _ Resource) (oauth.Tokens, error) {
	tokens, err := r.client.Refresh(ctx, refresh, r.client.Scopes)
	if errors.Is(err, oauth.ErrTransport) || errors.Is(err, oauth.ErrUnknownHost) || errors.Is(err, &oauth.Error{Kind: oauth.KindHTTP}) {
		if md, mdErr := r.owner.server(ctx, r.account.OAuth.Issuer, true); mdErr == nil && md.Token != r.client.Token {
			client := r.client
			client.Authorize, client.Token = md.Authorize, md.Token
			tokens, err = client.Refresh(ctx, refresh, client.Scopes)
		}
	}
	if errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "invalid_client"}) {
		if r.account.OAuth.Registered {
			r.owner.clientGone(ctx, r.account.ID, r.client.ClientID)
		}
		return oauth.Tokens{}, fmt.Errorf("accounts: the server no longer knows the app: %w", oauth.ErrInvalidGrant)
	}
	return tokens, err
}
