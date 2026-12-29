// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"slices"
	"sync"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/model"
)

// TokenSource gives an OAuth account a current access token for a resource, renewing it as its
// provider does (Tokens).
type TokenSource interface {
	AccessToken(ctx context.Context, account model.Account, r Resource) (model.Secret, error)
}

// Provider is who an account is with, as far as the engine's shared code is concerned. A build's
// composition registers its providers; the shared code asks the Registry and never names one.
type Provider interface {
	ID() model.ProviderID
	// Tokens renews the provider's OAuth tokens; nil for a provider whose accounts use passwords.
	Tokens() TokenSource
}

// Claimer is a provider that knows its addresses: by their domain, or where the domain's mail
// goes. Only the domain is looked up, never the address.
type Claimer interface {
	// Knows is whether the address's domain is one of the provider's own, without a lookup.
	Knows(email string) bool
	// Claims is Knows, else whether the domain's mail goes to the provider, which may look the
	// domain up.
	Claims(ctx context.Context, r doh.Resolver, email string) bool
}

// RecordKeeper is a provider that knows whether the owner of an account can add a DNS record
// for one of its addresses.
type RecordKeeper interface {
	OwnerKeepsRecords(a model.Account, address string) bool
}

// OwnerKeepsRecords asks the account's provider whether its owner can add a DNS record for the
// address; false for a provider that does not say.
func (s *Service) OwnerKeepsRecords(a model.Account, address string) bool {
	p, ok := s.Providers.Provider(a.Provider)
	if !ok {
		return false
	}
	k, ok := p.(RecordKeeper)
	return ok && k.OwnerKeepsRecords(a, address)
}

// PresetServers is where a password provider's account is: its mail servers and its CalDAV and
// CardDAV addresses.
type PresetServers struct {
	IMAP, SMTP      model.Endpoint
	CalDAV, CardDAV string
}

// PasswordProvider is a provider whose accounts sign in with a password at servers it knows:
// nothing is looked up for them, and the owner fills in nothing but the address and password.
type PasswordProvider interface {
	Provider
	// Preset is the address's servers.
	Preset(email string) PresetServers
	// NormalizePassword is the password as the provider's servers take it.
	NormalizePassword(model.Secret) model.Secret
}

// passwordProvider is the registered password provider with id; false for any other.
func (s *Service) passwordProvider(id model.ProviderID) (PasswordProvider, bool) {
	p, ok := s.Providers.Provider(id)
	if !ok {
		return nil, false
	}
	pp, ok := p.(PasswordProvider)
	return pp, ok
}

// NormalizePassword is password as the account's provider's servers take it (a password
// provider's NormalizePassword); as given for any other.
func (s *Service) NormalizePassword(provider model.ProviderID, password model.Secret) model.Secret {
	if pp, ok := s.passwordProvider(provider); ok {
		return pp.NormalizePassword(password)
	}
	return password
}

// Preset is a password provider's servers for the address; false for any other provider.
func (s *Service) Preset(id model.ProviderID, email string) (PresetServers, bool) {
	pp, ok := s.passwordProvider(id)
	if !ok {
		return PresetServers{}, false
	}
	return pp.Preset(email), true
}

// KnownProviderFor is whose an address is as the providers' own domains say: nothing is looked
// up, so it may answer a read an agent asked for an address of its choosing. ProviderFor, which
// looks the domain up, is for what the owner was asked about.
func (s *Service) KnownProviderFor(email string) model.ProviderID {
	for _, id := range s.Providers.IDs() {
		p, ok := s.Providers.Provider(id)
		if c, claims := p.(Claimer); ok && claims && c.Knows(email) {
			return id
		}
	}
	return model.Standard
}

// ProviderFor is whose an address is: the first registered provider that claims it, else the
// standard one; without a resolver, KnownProviderFor. The providers are asked before any of the
// address's own records are looked up.
func (s *Service) ProviderFor(ctx context.Context, email string) model.ProviderID {
	if s.DoH == nil {
		return s.KnownProviderFor(email)
	}
	for _, id := range s.Providers.IDs() {
		p, ok := s.Providers.Provider(id)
		if c, claims := p.(Claimer); ok && claims && c.Claims(ctx, s.DoH, email) {
			return id
		}
	}
	return model.Standard
}

// Standard is an account that goes by the standards alone: a password, or OAuth to its own server
// where that offers it (NewStandard). Every build registers it. The zero value renews no tokens:
// its accounts sign in with a password.
type Standard struct{ own *ownTokens }

// ID is model.Standard.
func (Standard) ID() model.ProviderID { return model.Standard }

// Tokens renews own-server OAuth accounts' tokens, each against its own server (NewStandard); nil
// for the zero value.
func (s Standard) Tokens() TokenSource {
	if s.own == nil {
		return nil
	}
	return s.own.tokens
}

// OwnerKeepsRecords is true: a standard account's domain is taken to be the owner's.
func (Standard) OwnerKeepsRecords(model.Account, string) bool { return true }

// Registry is a build's providers, in the order registered, and its sources of what needs the
// owner's attention (attention.go).
type Registry struct {
	mu        sync.RWMutex
	order     []model.ProviderID
	providers map[model.ProviderID]Provider
	// attention are the sources of what needs the owner's attention (RegisterAttention).
	attention []AttentionSource
}

// NewRegistry is a registry of providers; of two with one id, the first is kept.
func NewRegistry(providers ...Provider) *Registry {
	r := &Registry{}
	for _, p := range providers {
		r.Register(p)
	}
	return r
}

// Register adds p, unless a provider with its id is already there.
func (r *Registry) Register(p Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providers == nil {
		r.providers = map[model.ProviderID]Provider{}
	}
	if _, ok := r.providers[p.ID()]; ok {
		return
	}
	r.providers[p.ID()] = p
	r.order = append(r.order, p.ID())
}

// Provider is the provider with id; false when the build does not carry it.
func (r *Registry) Provider(id model.ProviderID) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

// IDs is every provider's id, in the order registered.
func (r *Registry) IDs() []model.ProviderID {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.order)
}

// Carries is whether the account's provider is in this build. An account whose provider is not
// is kept, and never synced.
func (r *Registry) Carries(a model.Account) bool {
	_, ok := r.Provider(a.Provider)
	return ok
}
