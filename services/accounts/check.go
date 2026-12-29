// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
)

// Credential is how an account proves who it is: its password, or an OAuth access token.
// Exactly one is set.
type Credential struct {
	Password    model.Secret
	AccessToken model.Secret
	// Bearer: AccessToken signs in by OAUTHBEARER (RFC 7628), not XOAUTH2 (UsesOAuthBearer).
	Bearer bool
}

// SMTP is the credential as the SMTP client takes it.
func (c Credential) SMTP() smtp.Credential {
	return smtp.Credential{Password: c.Password, AccessToken: c.AccessToken, Bearer: c.Bearer}
}

// ErrUnknownSecurity is an endpoint whose security is none of lineconn's.
var ErrUnknownSecurity = errors.New("accounts: unknown transport security")

// CheckError is a check that failed, and at which server. Err is the protocol's own error (an
// *imap.Error or *smtp.Error), which carries no credential.
type CheckError struct {
	// Server is "imap" or "smtp".
	Server string
	Err    error
}

func (e *CheckError) Error() string { return fmt.Sprintf("accounts: %s sign-in: %v", e.Server, e.Err) }
func (e *CheckError) Unwrap() error { return e.Err }

// Check is whether the account's servers take its credential: it signs in to IMAP, then to
// SMTP, and sends nothing. It is run before an account is kept, so a wrong password keeps
// nothing.
func Check(ctx context.Context, a model.Account, c Credential, o lineconn.Options) error {
	imapAt, ok := Endpoint(a.IMAP)
	if !ok {
		return &CheckError{Server: "imap", Err: ErrUnknownSecurity}
	}
	smtpAt, ok := Endpoint(a.SMTP)
	if !ok {
		return &CheckError{Server: "smtp", Err: ErrUnknownSecurity}
	}
	client, err := imap.Connect(ctx, imapAt, o)
	if err != nil {
		return &CheckError{Server: "imap", Err: err}
	}
	c.Bearer = UsesOAuthBearer(a)
	err = SignInIMAP(ctx, client, a, c)
	client.Logout(ctx)
	if err != nil {
		return &CheckError{Server: "imap", Err: err}
	}
	if err := smtp.SignIn(ctx, smtpAt, o, a.User, c.SMTP()); err != nil {
		return &CheckError{Server: "smtp", Err: err}
	}
	return nil
}

// SignInIMAP signs the connection in as the account with its credential: LOGIN with a password,
// OAUTHBEARER naming the account's IMAP host and port for an own-server OAuth account
// (UsesOAuthBearer), XOAUTH2 for any other token.
func SignInIMAP(ctx context.Context, c *imap.Client, a model.Account, cred Credential) error {
	switch {
	case cred.AccessToken.IsZero():
		return c.Login(ctx, a.User, cred.Password)
	case UsesOAuthBearer(a):
		return c.AuthenticateOAuthBearer(ctx, a.User, a.IMAP.Host, a.IMAP.Port, cred.AccessToken)
	}
	return c.AuthenticateXOAuth2(ctx, a.User, cred.AccessToken)
}

// Endpoint is where a model endpoint is, for the connection; false when its security is none
// of lineconn's.
func Endpoint(e model.Endpoint) (lineconn.Endpoint, bool) {
	s := lineconn.Security(e.Security)
	switch s {
	case lineconn.TLS, lineconn.StartTLS, lineconn.PlainLoopbackOnly:
		return lineconn.Endpoint{Host: e.Host, Port: e.Port, Security: s}, true
	}
	return lineconn.Endpoint{}, false
}
