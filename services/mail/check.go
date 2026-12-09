// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// Check signs in to the account's servers again with its stored credential, sending nothing:
// nil when both take it, else a SignInError. An account whose mail comes over Graph asks Graph
// for its mailbox and Inbox instead, on the Graph its sync uses, its error read as its sync's is.
// ErrNoSuchAccount for an id no account has.
func (c *Coordinator) Check(ctx context.Context, id model.AccountID) error {
	ctx = model.BackgroundOf(ctx)
	a, err := c.cfg.Store.Account(ctx, id)
	if errors.Is(err, store.ErrNoSuchAccount) {
		return ErrNoSuchAccount
	}
	if err != nil {
		return storeErr(err)
	}
	if a.MailVia == model.MailViaGraph {
		base := ""
		if c.cfg.GraphBase != nil {
			base = c.cfg.GraphBase(a)
		}
		return NewGraphSyncer(Config{Account: a, Store: c.cfg.Store, Accounts: c.cfg.Accounts}, base).check(ctx)
	}
	cred, err := c.cfg.Accounts.Credentials(ctx, a)
	if err != nil {
		return credentialErr(err)
	}
	return SignInError(accounts.Check(ctx, a, cred, c.cfg.Accounts.TLS))
}

// SignInError is a failed check of an account's servers (accounts.Check, as an add runs it) as a
// SyncError, which carries no credential; nil for nil.
func SignInError(err error) error {
	var ce *accounts.CheckError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ce) && ce.Server == "smtp":
		return smtpErr(ce.Err)
	case errors.As(err, &ce):
		return imapErr(ce.Err)
	}
	return credentialErr(err)
}

// SignInRefused is whether an error is a sign-in the owner must mend (a password refused or
// gone), not a server that could not be reached or failed otherwise.
func SignInRefused(err error) bool {
	var se *SyncError
	return errors.As(err, &se) && stateOf(se) == StateSignInNeeded
}
