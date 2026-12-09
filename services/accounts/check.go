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
	if c.AccessToken.IsZero() {
		err = client.Login(ctx, a.User, c.Password)
	} else {
		err = client.AuthenticateXOAuth2(ctx, a.User, c.AccessToken)
	}
	client.Logout(ctx)
	if err != nil {
		return &CheckError{Server: "imap", Err: err}
	}
	if err := smtp.SignIn(ctx, smtpAt, o, a.User, smtp.Credential(c)); err != nil {
		return &CheckError{Server: "smtp", Err: err}
	}
	return nil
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
