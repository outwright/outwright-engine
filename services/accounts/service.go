// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/store"
)

// Service keeps the owner's mail accounts: their rows in Store, their passwords and refresh
// tokens in Secrets and nowhere else.
type Service struct {
	Store     *store.Store
	Secrets   platform.Secrets
	Providers *Registry
	// TLS is the connections' settings: the system's trust in production (the zero value), the
	// fakes' CA in tests.
	TLS lineconn.Options
	// DoH finds an address's servers when the owner gives none.
	DoH doh.Resolver
	// Probe asks a DAV /.well-known/ address where it leads; nil is dav.ProbeWellKnown over TLS.
	Probe Probe
	// Browser shows an OAuth provider's sign-in page; nil signs in to none.
	Browser platform.Browser
	// SignInTimeout is how long a sign-in waits for the browser to come back; zero is
	// oauth.DefaultLoopbackTimeout.
	SignInTimeout time.Duration
	// Sources are where the servers' own lists of an account's addresses come from, in the order
	// asked (Suggested); the build's composition registers them.
	Sources []AddressSource
	// JMAPHost is where an account's JMAP server is (host[:port]); nil is its IMAP host.
	JMAPHost func(model.Account) string
	// JMAPHTTP is the client JMAP is spoken with; nil is http.DefaultClient.
	JMAPHTTP *http.Client
	// ClientDocument is the build's Client ID Metadata Document's URL, the client id an own server
	// that offers no dynamic registration may know Outwright by; "" for none.
	ClientDocument string
	// LookupOAuth finds an own server's offer of a sign-in by OAuth; nil is FindOAuth. The tests'
	// environment looks up none on the network.
	LookupOAuth func(ctx context.Context, email string, d Discovery, jmap, calDAV, cardDAV string, probeIMAP bool) (OAuthOffer, bool)
	// oauthAfter fires when OwnOAuth's lookup has had ownOAuthLookup; nil is time.After. The
	// tests fire it by hand.
	oauthAfter func(time.Duration) <-chan time.Time
	// OAuthOfferChanged is told each account whose servers' offer of a sign-in by OAuth (the daily
	// check's finding) or whose way of signing in changed; nil tells no one.
	OAuthOfferChanged func(model.AccountID)

	// Log notes what goes wrong beside an answer (a store write a sign-in could not make); nil
	// notes nothing.
	Log *slog.Logger
	// Fault is told a fault of ours a sign-in met (a provider refusing our registration); nil
	// tells nobody.
	Fault *fault.Reporter

	// offers are the offers of a sign-in by OAuth Add account's lookup found, by address (OwnOAuth).
	offersMu sync.Mutex
	offers   map[string]heldOffer

	// sessions are the accounts' JMAP sessions (JMAP), each kept until its sign-in is refused or
	// the account's server or sign-in changes.
	sessionsMu sync.Mutex
	sessions   map[model.AccountID]keptSession
	// openRefused are the accounts whose token was refused as their JMAP session was opened, and
	// whether a renewed one is worth a try (JMAPRefused reads it once).
	openRefused map[model.AccountID]bool

	// editing is each account's turn for a change of its settings (Change) and its removal, one at
	// a time, so that what is tried together is kept together.
	mu      sync.Mutex
	editing map[model.AccountID]chan struct{}
	// waitingTurns is how many wait for an account's turn now, for the tests to see.
	waitingTurns atomic.Int32

	// Behind runs the checks of the servers' software behind a read, which end when it is halted
	// (nil: the service's own).
	Behind *model.Behind
	// Now is the clock what was learned of the servers ages by; nil is the system's.
	Now func() time.Time

	// checking are the accounts whose servers' software is being asked now (Software), one check
	// at a time each.
	softwareMu sync.Mutex
	checking   map[model.AccountID]chan struct{}
	ownBehind  model.Behind
	// afterCheckStarts runs in Software between starting a check and answering: the tests'.
	afterCheckStarts func()
	// offerChecking are the accounts whose daily check for an offer of OAuth runs now (LookForOAuth),
	// under softwareMu.
	offerChecking map[model.AccountID]bool
}

// turn waits for the account's turn (editing) and answers how to give it back; ctx's error when it
// ends first, the turn not taken.
func (s *Service) turn(ctx context.Context, id model.AccountID) (func(), error) {
	s.mu.Lock()
	if s.editing == nil {
		s.editing = map[model.AccountID]chan struct{}{}
	}
	t := s.editing[id]
	if t == nil {
		t = make(chan struct{}, 1)
		s.editing[id] = t
	}
	s.mu.Unlock()
	select {
	case t <- struct{}{}:
		return func() { <-t }, nil
	default:
	}
	s.waitingTurns.Add(1)
	defer s.waitingTurns.Add(-1)
	select {
	case t <- struct{}{}:
		return func() { <-t }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// AddRequest is a new standard account: its servers and a password.
type AddRequest struct {
	Email       string
	DisplayName string
	Password    model.Secret
	// User is the user name both servers sign in with; empty, the address.
	User string
	// IMAP and SMTP are the servers the owner gave; nil ones are discovered from the address.
	IMAP, SMTP *model.Endpoint
	// CalDAV and CardDAV are the DAV addresses the owner gave, kept as given and never looked
	// up; empty ones are looked for (LookForDAV).
	CalDAV, CardDAV string
	// NoCalendars and NoContacts: the owner switched that side off on Add account; it is off,
	// and nothing is looked for or asked about for it.
	NoCalendars, NoContacts bool
	// ConsentOutsideDomain is the owner's yes to discovered servers outside the address's domain,
	// the CalDAV and CardDAV addresses found among them.
	ConsentOutsideDomain bool
	// Provider is a password provider the owner chose for the address (its domain did not say);
	// empty, whose the address is is looked up.
	Provider model.ProviderID
	// UseJMAP is the owner's Use JMAP for the account, kept with it; nil leaves it on.
	UseJMAP *bool
}

// settings are the account settings the request keeps with the account.
func (r AddRequest) settings() map[string]string {
	if r.UseJMAP == nil {
		return nil
	}
	return map[string]string{store.SettingUseJMAP: boolJSON(*r.UseJMAP)}
}

// ErrNoSuchPasswordProvider is a provider named for an add that this build does not carry as one
// whose accounts sign in with a password.
var ErrNoSuchPasswordProvider = errors.New("accounts: no such provider to add an account with a password")

// ErrBadDAVAddress is a given CalDAV or CardDAV address that is no https URL (http only to the
// loopback).
var ErrBadDAVAddress = errors.New("accounts: a DAV address is an https URL")

// ErrNeedsConsent is discovered servers outside the address's domain without the owner's yes;
// the error is a *NeedsConsentError naming them.
var ErrNeedsConsent = errors.New("accounts: servers outside the address's domain need the owner's consent")

// NeedsConsentError names the discovered hosts outside the address's domain. Nothing was sent
// to them.
type NeedsConsentError struct{ Hosts []string }

func (e *NeedsConsentError) Error() string {
	return ErrNeedsConsent.Error() + ": " + strings.Join(e.Hosts, ", ")
}

// Is matches ErrNeedsConsent.
func (e *NeedsConsentError) Is(target error) bool { return target == ErrNeedsConsent }

// ErrNoSuchAccount is an account that is not there (any longer): Update never makes one.
var ErrNoSuchAccount = errors.New("accounts: no such account")

// ErrProviderUnavailable is an account of a provider this build does not carry.
var ErrProviderUnavailable = errors.New("accounts: the provider is not in this build")

// Add finds the address's servers (unless given) and its CalDAV and CardDAV addresses (unless
// given or switched off, LookForDAV, asking without credentials), checks that the mail servers
// take the password, and only then keeps the account and its password. A discovered server or
// DAV address outside the address's domain gets nothing, no connection and no password, without
// ConsentOutsideDomain: every such host is named in one NeedsConsentError before anything is
// sent. A failed check keeps nothing. The DAV addresses are confirmed with the password, and a
// DAV failure never fails the add.
func (s *Service) Add(ctx context.Context, r AddRequest) (model.Account, error) {
	added, err := s.AddAccount(ctx, r)
	return added.Account, err
}

// AddAccount is Add, with what the DAV servers refused when asked with the password: the add
// succeeds without them, and the owner is told.
func (s *Service) AddAccount(ctx context.Context, r AddRequest) (Added, error) {
	if _, ok := s.Providers.Provider(model.Standard); !ok {
		return Added{}, ErrProviderUnavailable
	}
	if r.Password.IsZero() {
		return Added{}, ErrNoPassword
	}
	// A provider named for the add is that one, or nothing; servers the owner typed are the own
	// server's; else the providers are asked whose the address is.
	if r.Provider != "" {
		pp, ok := s.passwordProvider(r.Provider)
		if !ok {
			return Added{}, ErrNoSuchPasswordProvider
		}
		return s.addPreset(ctx, pp, r)
	}
	if r.IMAP == nil || r.SMTP == nil {
		if pp, ok := s.passwordProvider(s.ProviderFor(ctx, r.Email)); ok {
			return s.addPreset(ctx, pp, r)
		}
	}
	domain, ok := Domain(r.Email)
	if !ok {
		return Added{}, ErrNoDomain
	}
	calDAV, err := GivenDAV(r.CalDAV)
	if err != nil {
		return Added{}, err
	}
	cardDAV, err := GivenDAV(r.CardDAV)
	if err != nil {
		return Added{}, err
	}
	imapAt, smtpAt, outside, err := s.servers(ctx, r, domain)
	if err != nil {
		return Added{}, err
	}
	existing, err := s.Store.Accounts(ctx)
	if err != nil {
		return Added{}, err
	}
	a := model.NewAccount(model.NewAccountID(), r.Email, imapAt, smtpAt)
	a.DisplayName = r.DisplayName
	if r.User != "" {
		a.User = r.User
	}
	a.CalDAV, a.CardDAV = calDAV, cardDAV
	// A side switched off keeps the address given, for when it is turned on again.
	a.CalDAVOff, a.CardDAVOff = r.NoCalendars, r.NoContacts
	a.Signature, a.SignatureIsDefault = s.signatureForNew(ctx), true
	a.SortOrder = len(existing)
	a.ColorIndex = len(existing) % model.Colors
	if err := a.Validate(); err != nil {
		return Added{}, err
	}
	// Calendars and contacts are looked for before anything is sent: an address found outside
	// the domain is asked about with the servers.
	a, _ = s.LookForDAV(ctx, a)
	for _, waiting := range []string{a.CalDAVUnconfirmed, a.CardDAVUnconfirmed} {
		if u, err := url.Parse(waiting); waiting != "" && err == nil && u.Hostname() != "" {
			if host := normalizeHost(u.Hostname()); !slices.Contains(outside, host) {
				outside = append(outside, host)
			}
		}
	}
	if len(outside) > 0 && !r.ConsentOutsideDomain {
		return Added{}, &NeedsConsentError{Hosts: outside}
	}
	if a.CalDAVUnconfirmed != "" {
		a.CalDAV, a.CalDAVUnconfirmed = a.CalDAVUnconfirmed, ""
	}
	if a.CardDAVUnconfirmed != "" {
		a.CardDAV, a.CardDAVUnconfirmed = a.CardDAVUnconfirmed, ""
	}
	if err := Check(ctx, a, Credential{Password: r.Password}, s.TLS); err != nil {
		return Added{}, err
	}
	// Calendars and contacts: never a reason to fail the add, since mail works without them.
	a, refused := s.confirmDAV(ctx, a, r.Password)
	if err := KeepSecret(s.Secrets, PasswordKey(a.ID), a, r.Password); err != nil {
		return Added{}, fmt.Errorf("accounts: keeping the password: %w", err)
	}
	if err := s.Store.SaveAccountWith(ctx, a, r.settings()); err != nil {
		_ = s.Secrets.Remove(PasswordKey(a.ID))
		return Added{}, err
	}
	return Added{Account: a, Refused: refused}, nil
}

// servers is the request's servers, the missing ones discovered, with the discovered hosts
// outside the domain, which need the owner's consent.
func (s *Service) servers(ctx context.Context, r AddRequest, domain string) (imapAt, smtpAt model.Endpoint, outside []string, err error) {
	if r.IMAP != nil && r.SMTP != nil {
		return *r.IMAP, *r.SMTP, nil, nil
	}
	if s.DoH == nil {
		return model.Endpoint{}, model.Endpoint{}, nil, errors.New("accounts: no resolver to find the servers with")
	}
	d, err := Discover(ctx, s.DoH, r.Email)
	if err != nil {
		return model.Endpoint{}, model.Endpoint{}, nil, err
	}
	pick := func(given *model.Endpoint, found model.Endpoint) model.Endpoint {
		if given != nil {
			return *given
		}
		if found.Host != domain && !strings.HasSuffix(found.Host, "."+domain) && !slices.Contains(outside, found.Host) {
			outside = append(outside, found.Host)
		}
		return found
	}
	imapAt, smtpAt = pick(r.IMAP, d.IMAP), pick(r.SMTP, d.SMTP)
	return imapAt, smtpAt, outside, nil
}

// FoundDAV is the CalDAV and CardDAV addresses found for an address whose mail servers are
// these (FindDAV, asking without credentials), for Add account's form; a zero DAVFound where none
// was found.
func (s *Service) FoundDAV(ctx context.Context, email string, imapAt, smtpAt model.Endpoint) (calDAV, cardDAV DAVFound) {
	a := model.NewAccount(model.NewAccountID(), email, imapAt, smtpAt)
	probe := s.probe()
	calDAV, _, _ = FindDAV(ctx, CalDAV, a, s.DoH, probe)
	cardDAV, _, _ = FindDAV(ctx, CardDAV, a, s.DoH, probe)
	return calDAV, cardDAV
}

// OutsideHosts are the hosts of these found servers outside the address's domain, each once.
func OutsideHosts(email string, servers ...model.Endpoint) []string {
	domain, _ := Domain(email)
	var out []string
	for _, e := range servers {
		host := normalizeHost(e.Host)
		if host != "" && host != domain && !strings.HasSuffix(host, "."+domain) && !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out
}

// List is every account, in the owner's order.
func (s *Service) List(ctx context.Context) ([]model.Account, error) { return s.Store.Accounts(ctx) }

// Leave starts the account's removal: its password, refresh token and the access tokens held for
// it go, then it is marked leaving, so nothing syncs it and Accounts leaves it out. What is kept of
// it goes after (FinishRemoval, or the store's upkeep). The secrets go first, so no removal, cut
// off or failed, leaves one behind: a secret that cannot be taken leaves the account as it was,
// and the removal failed. It takes the account's turn (Change), so a change under way ends first.
func (s *Service) Leave(ctx context.Context, id model.AccountID) error {
	release, err := s.turn(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	// A source told of the leaving signs out while it still can, before the secrets go.
	if a, err := s.Store.Account(ctx, id); err == nil {
		for _, src := range s.Sources {
			if l, ok := src.(Leaver); ok {
				if err := l.Leaving(ctx, a); err != nil {
					return err
				}
			}
		}
	}
	if err := s.forget(id); err != nil {
		return err
	}
	return s.Store.LeaveAccount(ctx, id)
}

// forget takes everything the account kept outside the store: its JMAP sessions, its sources' and
// providers' tokens, its password and its refresh token.
func (s *Service) forget(id model.AccountID) error {
	s.ForgetJMAP(id)
	for _, src := range s.Sources {
		if f, ok := src.(interface{ Forget(model.AccountID) }); ok {
			f.Forget(id)
		}
	}
	for _, pid := range s.Providers.IDs() {
		if p, ok := s.Providers.Provider(pid); ok {
			if f, ok := p.Tokens().(interface{ Forget(model.AccountID) }); ok {
				f.Forget(id)
			}
		}
	}
	return errors.Join(s.Secrets.Remove(PasswordKey(id)), s.Secrets.Remove(RefreshKey(id)))
}

// FinishRemoval deletes what is kept of an account leaving (Leave) and the account, told (when not
// nil) how far the deletion of its mail has got; cut off, it leaves the account leaving, for the
// next removal of it or the store's upkeep to go on with.
func (s *Service) FinishRemoval(ctx context.Context, id model.AccountID, told func(done, total int)) error {
	return s.Store.FinishRemovingAccount(ctx, id, told)
}

// Remove removes the account with its folders, messages and queued changes, then its password,
// its refresh token and the access tokens held for it (Leave, then FinishRemoval).
func (s *Service) Remove(ctx context.Context, id model.AccountID) error {
	if err := s.Leave(ctx, id); err != nil {
		return err
	}
	return s.FinishRemoval(ctx, id, nil)
}

// addPreset is Add for a password provider's account: its servers as the provider has them,
// nothing looked up and nothing asked about, the password as its servers take it.
func (s *Service) addPreset(ctx context.Context, pp PasswordProvider, r AddRequest) (Added, error) {
	email := strings.TrimSpace(r.Email)
	if _, ok := Domain(email); !ok {
		return Added{}, ErrNoDomain
	}
	password := pp.NormalizePassword(r.Password)
	if password.IsZero() {
		return Added{}, ErrNoPassword
	}
	preset := pp.Preset(email)
	existing, err := s.Store.Accounts(ctx)
	if err != nil {
		return Added{}, err
	}
	a := model.NewAccount(model.NewAccountID(), email, preset.IMAP, preset.SMTP)
	a.Provider = pp.ID()
	a.DisplayName = r.DisplayName
	a.CalDAV, a.CardDAV = preset.CalDAV, preset.CardDAV
	a.CalDAVOff, a.CardDAVOff = r.NoCalendars, r.NoContacts
	a.Signature, a.SignatureIsDefault = s.signatureForNew(ctx), true
	a.SortOrder = len(existing)
	a.ColorIndex = len(existing) % model.Colors
	if err := a.Validate(); err != nil {
		return Added{}, err
	}
	if err := Check(ctx, a, Credential{Password: password}, s.TLS); err != nil {
		return Added{}, err
	}
	a, refused := s.confirmDAV(ctx, a, password)
	if err := KeepSecret(s.Secrets, PasswordKey(a.ID), a, password); err != nil {
		return Added{}, fmt.Errorf("accounts: keeping the password: %w", err)
	}
	if err := s.Store.SaveAccountWith(ctx, a, r.settings()); err != nil {
		_ = s.Secrets.Remove(PasswordKey(a.ID))
		return Added{}, err
	}
	return Added{Account: a, Refused: refused}, nil
}

// DiscoverFor is the address's servers and whose it is: a password provider's preset, or else
// what Discover finds for a standard account.
func (s *Service) DiscoverFor(ctx context.Context, email string) (Discovery, model.ProviderID, error) {
	id := s.ProviderFor(ctx, email)
	if pp, ok := s.passwordProvider(id); ok {
		if _, ok := Domain(strings.TrimSpace(email)); !ok {
			return Discovery{}, "", ErrNoDomain
		}
		preset := pp.Preset(email)
		return Discovery{IMAP: preset.IMAP, SMTP: preset.SMTP}, id, nil
	}
	if s.DoH == nil {
		return Discovery{}, "", errors.New("accounts: no resolver to find the servers with")
	}
	d, err := Discover(ctx, s.DoH, email)
	return d, model.Standard, err
}

// Reset runs drop, the drop of what is held of the account's mail, calendars and contacts, in the
// account's turn (Change), so a change under way ends first, then lets go of the JMAP session kept
// for it and has every source forget it: the server is met as anew. The account, its password
// and its tokens stay.
func (s *Service) Reset(ctx context.Context, id model.AccountID, drop func(context.Context) error) error {
	release, err := s.turn(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if err := drop(ctx); err != nil {
		return err
	}
	s.ForgetJMAP(id)
	for _, src := range s.Sources {
		if f, ok := src.(interface{ Forget(model.AccountID) }); ok {
			f.Forget(id)
		}
	}
	return nil
}

// log is the service's logger, or one that notes nothing.
func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}
