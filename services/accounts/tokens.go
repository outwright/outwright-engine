// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// Resource is the service an access token is for. Some providers issue a token for one resource
// at a time; the same refresh token is redeemed for each.
type Resource string

// The resources.
const (
	// ResourceMail is IMAP and SMTP (XOAUTH2); the sign-in's own token.
	ResourceMail Resource = "mail"
	// ResourceGraph is Graph: calendars and contacts.
	ResourceGraph Resource = "graph"
	// ResourceSubmission is SMTP submission (XOAUTH2) for an account whose mail goes another way,
	// for what that way cannot carry. A provider that has none gives no scopes for it.
	ResourceSubmission Resource = "submission"
)

// ErrSubmissionNotGranted is a submission token the server would not give: the sign-in never
// consented to it. It is the submission's alone; the account stays signed in.
var ErrSubmissionNotGranted = errors.New("accounts: submission not granted")

// ScopeReader is a token source that tells what an account's token for a resource was granted
// (Tokens), so a call can tell a consent missing from a refusal of another kind.
type ScopeReader interface {
	GrantedScopes(ctx context.Context, a model.Account, r Resource) ([]string, error)
}

var _ ScopeReader = (*Tokens)(nil)

// graphResource is the address Graph's scopes may be named under.
const graphResource = "https://graph.microsoft.com/"

// HasScope is whether scope is among granted, either named with Graph's address or without it.
func HasScope(granted []string, scope string) bool {
	want := strings.TrimPrefix(scope, graphResource)
	return slices.ContainsFunc(granted, func(g string) bool { return strings.TrimPrefix(g, graphResource) == want })
}

// Refresher renews an access token for a resource from a refresh token.
type Refresher interface {
	Refresh(ctx context.Context, refresh model.Secret, r Resource) (oauth.Tokens, error)
}

// OAuthRefresher renews with a provider's OAuth client, asking for the resource's scopes.
type OAuthRefresher struct {
	Client oauth.Client
	Scopes func(Resource) []string
}

// Refresh redeems refresh for r's scopes.
func (o OAuthRefresher) Refresh(ctx context.Context, refresh model.Secret, r Resource) (oauth.Tokens, error) {
	return o.Client.Refresh(ctx, refresh, o.Scopes(r))
}

// KeepSignIn keeps a sign-in's refresh token in the secret store, bound to the account's servers
// (KeepSecret), so the account stays signed in. An answer without one (no offline_access) is
// oauth.ErrMalformed: the account could not be kept.
func KeepSignIn(secrets platform.Secrets, a model.Account, t oauth.Tokens) error {
	if t.Refresh.IsZero() {
		return oauth.ErrMalformed
	}
	if err := KeepSecret(secrets, RefreshKey(a.ID), a, t.Refresh); err != nil {
		return fmt.Errorf("accounts: keeping the refresh token: %w", err)
	}
	return nil
}

const (
	// renewMargin is how long before it expires a token stops being handed out.
	renewMargin = 5 * time.Minute
	// retryAfter is how long a mail token renewed and refused again is trusted to be refused for
	// good: a tenant with IMAP and SMTP sign-in turned off refuses every token.
	retryAfter = time.Minute
	// waits is how many renewals a caller waits through before it gives up for now.
	waits = 8
)

// Tokens keeps OAuth accounts' access tokens, one per account and resource, in memory only,
// renewed from the secret store's refresh token when less than five minutes remain (half its
// life for a token given less than ten). One renewal runs at a time per account, whichever
// resource asked, and every caller that asks meanwhile waits for it and gets its token. Each
// renewal keeps the rotated refresh token. A refresh token the server refused (invalid_grant, or
// the owner asked for: interaction_required, login_required) is not tried again, for any
// resource: ErrNeedsSignIn until a sign-in keeps another. A submission token's refusal is the one
// exception: the submission's alone (ErrSubmissionNotGranted). A port of TokenSource.swift.
type Tokens struct {
	Secrets   platform.Secrets
	Refresher Refresher
	// ForAccount is the refresher for one account, when each account has its own (an own server's);
	// nil is Refresher for every account.
	ForAccount func(ctx context.Context, a model.Account) (Refresher, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// KeepTenant is told the tenant an id token named on a renewal, once per account and tenant
	// while the process runs; the caller keeps it on the account if it differs. Nil does nothing.
	KeepTenant func(ctx context.Context, id model.AccountID, tenant string)

	mu       sync.Mutex
	accounts map[model.AccountID]*accountTokens
	// renewing is how many renewals run now and mostRenewing the most that ran at once, with
	// mu held; waiters is how many callers wait on a renewal now: for the tests to see.
	renewing, mostRenewing int
	waiters                atomic.Int32
}

type accountTokens struct {
	held      map[Resource]heldToken
	renewedAt map[Resource]time.Time
	// refused is the refresh token the server refused; zero when none was.
	refused model.Secret
	renewal *renewal
	// tenant is the last tenant told to KeepTenant; pending is one a renewal found, not yet told.
	tenant, pending string
	// gone is an account removed while a renewal ran: the renewal keeps nothing.
	gone bool
	// unkept is a rotated refresh token the secret store refused to keep: the next renewal
	// redeems it (the server may have retired the stored one) and tries to keep its successor.
	unkept model.Secret
	// keeping is held while a renewal writes the account's refresh token, outside t.mu so a slow
	// secret store holds up no other account; Forget waits on it.
	keeping sync.Mutex
}

type heldToken struct {
	token     model.Secret
	scopes    []string
	keepUntil time.Time
}

// renewal is one under way; done closes once token or err is set.
type renewal struct {
	resource Resource
	done     chan struct{}
	token    model.Secret
	scopes   []string
	err      error
}

func (t *Tokens) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// account is id's tokens; t.mu is held.
func (t *Tokens) account(id model.AccountID) *accountTokens {
	if t.accounts == nil {
		t.accounts = map[model.AccountID]*accountTokens{}
	}
	a, ok := t.accounts[id]
	if !ok {
		a = &accountTokens{held: map[Resource]heldToken{}, renewedAt: map[Resource]time.Time{}}
		t.accounts[id] = a
	}
	return a
}

// AccessToken is a current access token for the account and resource, renewed when needed.
// ErrNeedsSignIn when the refresh token is gone or refused, or was kept for other servers than
// the account's (ReadSecret).
func (t *Tokens) AccessToken(ctx context.Context, a model.Account, r Resource) (model.Secret, error) {
	token, _, err := t.current(ctx, a, r)
	return token, err
}

// GrantedScopes is what the account's current token for the resource was granted, renewed as
// AccessToken renews it (one renewal per account, whichever resource or caller asked).
// ErrNeedsSignIn when the refresh token is gone or refused.
func (t *Tokens) GrantedScopes(ctx context.Context, a model.Account, r Resource) ([]string, error) {
	_, scopes, err := t.current(ctx, a, r)
	return slices.Clone(scopes), err
}

// current is the account's current token for the resource and what it was granted.
func (t *Tokens) current(ctx context.Context, account model.Account, r Resource) (model.Secret, []string, error) {
	id := account.ID
	for range waits {
		t.mu.Lock()
		a := t.account(id)
		if h, ok := a.held[r]; ok && t.now().Before(h.keepUntil) {
			t.mu.Unlock()
			return h.token, h.scopes, nil
		}
		rn := a.renewal
		if rn == nil {
			rn = &renewal{resource: r, done: make(chan struct{})}
			a.renewal = rn
			t.renewing++
			t.mostRenewing = max(t.mostRenewing, t.renewing)
			// The renewal is every waiter's, so it outlives this caller's context.
			go t.renew(context.WithoutCancel(ctx), account, a, rn)
		}
		t.mu.Unlock()
		t.waiters.Add(1)
		select {
		case <-rn.done:
		case <-ctx.Done():
			t.waiters.Add(-1)
			return model.Secret{}, nil, ctx.Err()
		}
		t.waiters.Add(-1)
		if rn.resource == r {
			return rn.token, rn.scopes, rn.err
		}
		// Another resource's renewal: a refusal of the refresh token is this one's too.
		if errors.Is(rn.err, ErrNeedsSignIn) {
			return model.Secret{}, nil, rn.err
		}
	}
	// Others keep renewing: this caller gives up for now rather than run a second renewal.
	return model.Secret{}, nil, fmt.Errorf("accounts: renewing the sign-in: %w", oauth.ErrTransport)
}

func (t *Tokens) renew(ctx context.Context, account model.Account, a *accountTokens, rn *renewal) {
	id := account.ID
	token, scopes, err := t.redeem(ctx, account, a, rn.resource)
	t.mu.Lock()
	rn.token, rn.scopes, rn.err = token, scopes, err
	t.renewing--
	pending := a.pending
	a.pending = ""
	if a.gone {
		pending = ""
	}
	if a.renewal == rn {
		a.renewal = nil
	}
	if a.gone && t.accounts[id] == a {
		delete(t.accounts, id)
	}
	t.mu.Unlock()
	if pending != "" && t.KeepTenant != nil {
		t.KeepTenant(ctx, id, pending)
	}
	close(rn.done)
}

// keepRotated keeps a rotated refresh token of an answer that would not do: in the secret store,
// else in memory (unkept), so the next renewal redeems it. An account removed meanwhile keeps
// nothing.
func (t *Tokens) keepRotated(account model.Account, a *accountTokens, rotated model.Secret) {
	a.keeping.Lock()
	defer a.keeping.Unlock()
	t.mu.Lock()
	gone := a.gone
	t.mu.Unlock()
	if gone {
		return
	}
	keepErr := KeepSecret(t.Secrets, RefreshKey(account.ID), account, rotated)
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.gone {
		return
	}
	if keepErr != nil {
		a.unkept = rotated
		return
	}
	a.unkept = model.Secret{}
}

func (t *Tokens) redeem(ctx context.Context, account model.Account, a *accountTokens, r Resource) (model.Secret, []string, error) {
	id := account.ID
	t.mu.Lock()
	refused, unkept := a.refused, a.unkept
	t.mu.Unlock()
	stored, ok := unkept, !unkept.IsZero()
	if !ok {
		var err error
		if stored, ok, err = ReadSecret(t.Secrets, RefreshKey(id), account); err != nil {
			return model.Secret{}, nil, fmt.Errorf("accounts: reading the refresh token: %w", err)
		}
	}
	if !ok && neverKept(t.Secrets, RefreshKey(id)) {
		return model.Secret{}, nil, ErrNeverSignedIn
	}
	if !ok || stored.IsZero() || (!refused.IsZero() && stored.Reveal() == refused.Reveal()) {
		return model.Secret{}, nil, ErrNeedsSignIn
	}
	refresher := t.Refresher
	if t.ForAccount != nil {
		var err error
		if refresher, err = t.ForAccount(ctx, account); err != nil {
			return model.Secret{}, nil, fmt.Errorf("accounts: renewing the sign-in: %w", err)
		}
	}
	if refresher == nil {
		return model.Secret{}, nil, ErrNeedsSignIn
	}
	tokens, err := refresher.Refresh(ctx, stored, r)
	if err != nil {
		// An answer that would not do may still have rotated the refresh token: kept, so the next
		// renewal redeems it rather than the one the server may have retired.
		if rotated := oauth.RotatedRefresh(err); !rotated.IsZero() {
			t.keepRotated(account, a, rotated)
		}
		if !needsOwner(err) {
			return model.Secret{}, nil, fmt.Errorf("accounts: renewing the sign-in: %w", err)
		}
		if r == ResourceSubmission {
			// Refused a scope the sign-in never consented to, not the refresh token: a dead one
			// is found by the account's own next renewal.
			return model.Secret{}, nil, ErrSubmissionNotGranted
		}
		t.mu.Lock()
		a.refused = stored
		clear(a.held)
		t.mu.Unlock()
		return model.Secret{}, nil, ErrNeedsSignIn
	}
	// The rotated token is kept first: if the secret store refuses it, no access token is held,
	// so the next call renews again, from the rotated token held here in memory rather than the
	// stored one the server may have retired. The write runs under the account's keeping lock
	// alone, so a slow store holds up no other account; Forget waits for it, so an account
	// removed meanwhile gets nothing back.
	a.keeping.Lock()
	defer a.keeping.Unlock()
	t.mu.Lock()
	gone := a.gone
	t.mu.Unlock()
	if gone {
		return model.Secret{}, nil, ErrNeedsSignIn
	}
	rotated := tokens.Refresh
	if rotated.IsZero() && !unkept.IsZero() {
		// Not rotated this time: the one redeemed is still the one to keep.
		rotated = unkept
	}
	var keepErr error
	if !rotated.IsZero() {
		keepErr = KeepSecret(t.Secrets, RefreshKey(id), account, rotated)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.gone {
		return model.Secret{}, nil, ErrNeedsSignIn
	}
	if keepErr != nil {
		a.unkept = rotated
		return model.Secret{}, nil, fmt.Errorf("accounts: keeping the refresh token: %w", keepErr)
	}
	a.unkept = model.Secret{}
	if who := tokens.Identity; who != nil && who.Tenant != "" && who.Tenant != a.tenant {
		a.tenant, a.pending = who.Tenant, who.Tenant
	}
	now := t.now()
	a.held[r] = heldToken{token: tokens.Access, scopes: tokens.Scopes, keepUntil: keepUntil(tokens.Expires, now)}
	a.renewedAt[r] = now
	return tokens.Access, tokens.Scopes, nil
}

// Invalidate tells that a server refused this token. When it is the one held for the resource,
// the next AccessToken renews it, and the answer is true. A mail token renewed less than a minute
// ago is kept and the answer is false: the caller fails as signed in but refused, with no new
// redemption. A token already replaced by another caller changes nothing (true).
func (t *Tokens) Invalidate(id model.AccountID, r Resource, refused model.Secret) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.account(id)
	h, ok := a.held[r]
	if !ok || h.token.Reveal() != refused.Reveal() {
		return true
	}
	// Renewed a moment ago and refused again: a second redemption would be refused the same way.
	// Graph asks at most once per request, so it always gets its one renewal.
	if at, ok := a.renewedAt[r]; ok && r == ResourceMail && t.now().Sub(at) < retryAfter {
		return false
	}
	delete(a.held, r)
	return true
}

// Hold holds a sign-in's access token, so the first sync after signing in needs no renewal, and
// lifts an earlier refusal.
func (t *Tokens) Hold(id model.AccountID, r Resource, tokens oauth.Tokens) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.account(id)
	a.held[r] = heldToken{token: tokens.Access, scopes: tokens.Scopes, keepUntil: keepUntil(tokens.Expires, t.now())}
	a.refused, a.unkept = model.Secret{}, model.Secret{}
	delete(a.renewedAt, r)
}

// Forget drops everything held for the account, as when it is removed. A renewal under way keeps
// nothing when it finishes: neither its rotated refresh token nor its access token.
func (t *Tokens) Forget(id model.AccountID) {
	if t == nil {
		return
	}
	t.mu.Lock()
	a, ok := t.accounts[id]
	if ok && a.renewal == nil {
		delete(t.accounts, id)
	} else if ok {
		clear(a.held)
		a.gone = true
	}
	t.mu.Unlock()
	// A renewal writing the account's refresh token finishes first, so whatever removes the
	// account's secrets after this removes that one too.
	if ok {
		a.keeping.Lock()
		a.keeping.Unlock() // nothing to do inside: waiting for the write is the point

	}
}

// keepUntil is when a token expiring at expires stops being handed out: renewMargin before, or
// half its remaining life before for one that lives less than twice the margin.
func keepUntil(expires, now time.Time) time.Time {
	life := max(0, expires.Sub(now))
	return expires.Add(-min(renewMargin, life/2))
}

// needsOwner is whether only the owner, signing in again, gets past this refusal: a scope asked
// that the sign-in no longer covers (invalid_scope) among them.
func needsOwner(err error) bool {
	return errors.Is(err, oauth.ErrInvalidGrant) ||
		errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "invalid_scope"}) ||
		errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "interaction_required"}) ||
		errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "login_required"})
}
