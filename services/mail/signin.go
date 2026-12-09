// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// invalidator is a token source that can be told a server refused a token (accounts.Tokens).
type invalidator interface {
	Invalidate(id model.AccountID, r accounts.Resource, refused model.Secret) bool
}

// signInRenewing runs attempt with cred. An access token the server refuses (refused says so of
// attempt's error) is dropped, renewed once and tried once more; refused again, or with no
// renewal to be had (one ran a moment ago), it is the server's refusal: the sign-in holds, the
// server takes no token (as a tenant with IMAP or SMTP sign-in turned off). Only a refresh token
// refused (accounts.ErrNeedsSignIn) needs signing in. A password, or any other failure, is
// attempt's own error.
func signInRenewing(ctx context.Context, svc *accounts.Service, a model.Account, cred accounts.Credential,
	attempt func(accounts.Credential) error, refused func(error) bool) error {
	err := attempt(cred)
	if err == nil || cred.AccessToken.IsZero() || !refused(err) {
		return err
	}
	if !invalidate(svc, a, cred.AccessToken) {
		return err
	}
	fresh, cerr := svc.Credentials(ctx, a)
	if cerr != nil {
		return credentialErr(cerr)
	}
	return attempt(fresh)
}

// invalidate tells the account's provider the server refused token; whether a renewed one is
// worth a try.
func invalidate(svc *accounts.Service, a model.Account, token model.Secret) bool {
	p, ok := svc.Providers.Provider(a.Provider)
	if !ok {
		return false
	}
	inv, ok := p.Tokens().(invalidator)
	return ok && inv.Invalidate(a.ID, accounts.ResourceMail, token)
}

// imapRefused is an IMAP sign-in the server refused.
func imapRefused(err error) bool { return errors.Is(err, imap.ErrAuthenticationFailed) }

// graphRefused is a Graph call the server refused the account's token for, after its one renewal.
func graphRefused(err error) bool { return errors.Is(err, graph.ErrUnauthorized) }

// smtpRefused is an SMTP sign-in the server refused.
func smtpRefused(err error) bool {
	var se *smtp.Error
	return errors.As(err, &se) && se.Kind == smtp.KindAuthenticationFailed
}
