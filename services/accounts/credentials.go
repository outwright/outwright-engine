// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/model"
)

// Why an account has no credential to sign in with.
var (
	// ErrNoPassword is a password account with no password in the secret store.
	ErrNoPassword = errors.New("accounts: no password")
	// ErrNeedsSignIn is an OAuth account whose provider renews no tokens in this build, or whose
	// refresh token is gone or refused: the owner signs in again.
	ErrNeedsSignIn = errors.New("accounts: needs sign-in")
	// ErrNeverSignedIn is ErrNeedsSignIn of an account no refresh token was ever kept for here (one
	// brought to this device): the owner signs in to it once.
	ErrNeverSignedIn = fmt.Errorf("%w: never signed in here", ErrNeedsSignIn)
	// ErrNoPasswordYet is ErrNoPassword of an account no password was ever kept for here.
	ErrNoPasswordYet = fmt.Errorf("%w: none kept here yet", ErrNoPassword)
	// ErrNoSubmission is an account whose provider has no SMTP submission beside its mail.
	ErrNoSubmission = errors.New("accounts: no submission")
)

// PasswordKey is the secret store's key for the account's password, kept bound to its servers
// (KeepSecret).
func PasswordKey(id model.AccountID) string { return "password/" + string(id) }

// RefreshKey is the secret store's key for the account's OAuth refresh token, kept bound to its
// servers (KeepSecret).
func RefreshKey(id model.AccountID) string { return "refresh/" + string(id) }

// Credentials is what signs the account in now: its password, or its provider's current access
// token. The same credential serves IMAP and SMTP. A secret kept for other servers than the
// account's is none (ReadSecret).
func (s *Service) Credentials(ctx context.Context, a model.Account) (Credential, error) {
	if a.Auth == model.AuthOAuth {
		p, ok := s.Providers.Provider(a.Provider)
		if !ok || p.Tokens() == nil {
			return Credential{}, ErrNeedsSignIn
		}
		token, err := p.Tokens().AccessToken(ctx, a, ResourceMail)
		if err != nil {
			return Credential{}, err
		}
		return Credential{AccessToken: token, Bearer: UsesOAuthBearer(a)}, nil
	}
	password, ok, err := ReadSecret(s.Secrets, PasswordKey(a.ID), a)
	if err != nil {
		return Credential{}, fmt.Errorf("accounts: reading the password: %w", err)
	}
	if !ok || password.IsZero() {
		if neverKept(s.Secrets, PasswordKey(a.ID)) {
			return Credential{}, ErrNoPasswordYet
		}
		return Credential{}, ErrNoPassword
	}
	return Credential{Password: password}, nil
}

// SubmissionCredential is what signs the account in to its SMTP endpoint for submission when its
// mail goes another way (ResourceSubmission): ErrNoSubmission when its provider has none,
// ErrSubmissionNotGranted when the sign-in never consented to it.
func (s *Service) SubmissionCredential(ctx context.Context, a model.Account) (Credential, error) {
	p, ok := s.Providers.Provider(a.Provider)
	op, isOAuth := p.(OAuthProvider)
	if a.Auth != model.AuthOAuth || !ok || !isOAuth || len(op.Scopes(ResourceSubmission)) == 0 {
		return Credential{}, ErrNoSubmission
	}
	if p.Tokens() == nil {
		return Credential{}, ErrNeedsSignIn
	}
	token, err := p.Tokens().AccessToken(ctx, a, ResourceSubmission)
	if err != nil {
		return Credential{}, err
	}
	return Credential{AccessToken: token}, nil
}
