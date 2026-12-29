// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"net/http"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
)

// invalidator is a token source that can be told a server refused a token (Tokens).
type invalidator interface {
	Invalidate(id model.AccountID, r Resource, refused model.Secret) bool
}

// GraphClient is a Graph client at base on the account's Graph token: a token Graph refuses is
// dropped and renewed once per request. The token is asked for first, so a sign-in that is gone
// is ErrNeedsSignIn before anything is sent; an account whose provider renews no tokens here is
// ErrNeedsSignIn too.
func GraphClient(ctx context.Context, s *Service, a model.Account, base string, hc *http.Client) (*graph.Client, error) {
	if s == nil || s.Providers == nil {
		return nil, ErrNeedsSignIn
	}
	p, ok := s.Providers.Provider(a.Provider)
	if !ok || p.Tokens() == nil {
		return nil, ErrNeedsSignIn
	}
	tokens := p.Tokens()
	if _, err := tokens.AccessToken(ctx, a, ResourceGraph); err != nil {
		return nil, err
	}
	c, err := graph.NewClient(base,
		func(ctx context.Context) (model.Secret, error) { return tokens.AccessToken(ctx, a, ResourceGraph) },
		func(_ context.Context, refused model.Secret) bool {
			inv, ok := tokens.(invalidator)
			return ok && inv.Invalidate(a.ID, ResourceGraph, refused)
		})
	if err != nil {
		return nil, err
	}
	c.HTTP, c.Account = hc, string(a.ID)
	return c, nil
}

// FreshGrantedScopes is what a fresh token of the account's for the resource was granted: the
// token held is let go and another is had through the account's one renewal (as every renewal
// goes), so consent taken back since the held one was given shows. False when the account's
// provider tells no scopes. ErrNeedsSignIn when the sign-in is gone or refused.
func FreshGrantedScopes(ctx context.Context, s *Service, a model.Account, r Resource) ([]string, bool, error) {
	if s == nil || s.Providers == nil {
		return nil, false, nil
	}
	p, ok := s.Providers.Provider(a.Provider)
	if !ok || p.Tokens() == nil {
		return nil, false, nil
	}
	tokens := p.Tokens()
	reader, ok := tokens.(ScopeReader)
	if !ok {
		return nil, false, nil
	}
	held, err := tokens.AccessToken(ctx, a, r)
	if err != nil {
		return nil, true, err
	}
	if inv, ok := tokens.(invalidator); ok {
		inv.Invalidate(a.ID, r, held)
	}
	granted, err := reader.GrantedScopes(ctx, a, r)
	return granted, true, err
}
