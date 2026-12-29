// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
)

// Why an extra sender address was not kept or changed.
var (
	// ErrSenderRefused is the account's SMTP server refusing the address as a sender
	// (SenderRefusedError says how).
	ErrSenderRefused = errors.New("accounts: the server refuses this sender address")
	// ErrSenderUnchecked is a check that could not be made: the server out of reach, or the
	// account not signed in. The address is not kept; trying again may do.
	ErrSenderUnchecked = errors.New("accounts: the sender address could not be checked")
	// ErrSenderExists is an address the account already sends from.
	ErrSenderExists = errors.New("accounts: the account already has this address")
	// ErrNoSuchSender is an address that is not one of the account's extra addresses.
	ErrNoSuchSender = errors.New("accounts: no such sender address")
)

// SenderRefusedError is the server's answer refusing an address.
type SenderRefusedError struct {
	Code int
	Text string
}

func (e *SenderRefusedError) Error() string {
	return fmt.Sprintf("accounts: the server refuses this sender address: %d %s", e.Code, e.Text)
}

// Is makes it ErrSenderRefused.
func (e *SenderRefusedError) Is(target error) bool { return target == ErrSenderRefused }

// AddAddress keeps a as one more address the account sends from. Unless accepted (a source the
// server's own word on its senders listed it), the account's SMTP server is asked first
// (smtp.CheckSender), and an address it refuses, or that could not be checked, is not kept. An
// account whose mail goes over Graph sends through no SMTP server: its address is not checked, and
// a sender Graph refuses fails on send.
func (s *Service) AddAddress(ctx context.Context, id model.AccountID, a model.SenderAddress, accepted bool) error {
	acct, err := s.Store.Account(ctx, id)
	if err != nil {
		return err
	}
	a.Email = strings.TrimSpace(a.Email)
	if err := model.CheckSenderAddress(a); err != nil {
		return err
	}
	if _, ok := acct.Sender(a.Email); ok {
		return ErrSenderExists
	}
	a.Signature, a.OwnSignature = "", false
	if err := withAddress(acct, a).Validate(); err != nil {
		return err
	}
	if !accepted && acct.MailVia != model.MailViaGraph {
		if err := s.checkSender(ctx, acct, a.Email); err != nil {
			return err
		}
	}
	// The check takes seconds: what changed on the account meanwhile is kept, read again in the
	// write.
	return s.Store.ChangeAccount(ctx, id, func(acct model.Account) (model.Account, error) {
		if _, ok := acct.Sender(a.Email); ok {
			return acct, ErrSenderExists
		}
		acct = withAddress(acct, a)
		return acct, acct.Validate()
	})
}

// withAddress is the account with a added to its extra addresses.
func withAddress(acct model.Account, a model.SenderAddress) model.Account {
	acct.Addresses = append(slices.Clone(acct.Addresses), a)
	return acct
}

// UpdateAddress keeps a's name and signature for the account's extra address a.Email.
func (s *Service) UpdateAddress(ctx context.Context, id model.AccountID, a model.SenderAddress) error {
	return s.Store.ChangeAccount(ctx, id, func(acct model.Account) (model.Account, error) {
		i := s.senderIndex(acct, a.Email)
		if i < 0 {
			return acct, ErrNoSuchSender
		}
		list := slices.Clone(acct.Addresses)
		list[i].Name, list[i].Signature, list[i].OwnSignature = a.Name, a.Signature, a.OwnSignature
		acct.Addresses = list
		return acct, acct.Validate()
	})
}

// RemoveAddress stops the account sending from its extra address email.
func (s *Service) RemoveAddress(ctx context.Context, id model.AccountID, email string) error {
	return s.Store.ChangeAccount(ctx, id, func(acct model.Account) (model.Account, error) {
		i := s.senderIndex(acct, email)
		if i < 0 {
			return acct, ErrNoSuchSender
		}
		acct.Addresses = slices.Delete(slices.Clone(acct.Addresses), i, i+1)
		return acct, nil
	})
}

// senderIndex is where email is among the account's extra addresses, -1 when it is not.
func (s *Service) senderIndex(a model.Account, email string) int {
	return slices.IndexFunc(a.Addresses, func(x model.SenderAddress) bool { return strings.EqualFold(x.Email, email) })
}

// checkSender asks the account's SMTP server whether it may send as email, the account's own
// address the recipient. An access token the server refuses is renewed and tried once more.
func (s *Service) checkSender(ctx context.Context, a model.Account, email string) error {
	at, ok := Endpoint(a.SMTP)
	if !ok {
		return fmt.Errorf("%w: %w", ErrSenderUnchecked, ErrUnknownSecurity)
	}
	attempt := func(c Credential) error {
		return smtp.CheckSender(ctx, at, s.TLS, a.User, c.SMTP(), email, a.Email)
	}
	c, err := s.Credentials(ctx, a)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSenderUnchecked, err)
	}
	err = attempt(c)
	if signInRefused(err) && !c.AccessToken.IsZero() && s.invalidate(a, c.AccessToken) {
		if c, cerr := s.Credentials(ctx, a); cerr == nil {
			err = attempt(c)
		}
	}
	var se *smtp.Error
	switch {
	case err == nil:
		return nil
	// Only a permanent answer (5yz) refuses the address; a transient one (4yz, RFC 5321 §4.2.1)
	// is the server not answering now, so the check could not be made.
	case errors.As(err, &se) && (se.Kind == smtp.KindRejected || se.Kind == smtp.KindRecipientRejected) && se.Code >= 500:
		return &SenderRefusedError{Code: se.Code, Text: se.Text}
	case errors.As(err, &se) && se.Kind == smtp.KindInvalidRecipient:
		return fmt.Errorf("%w: sender address %q", model.ErrInvalidAccount, email)
	}
	return fmt.Errorf("%w: %w", ErrSenderUnchecked, err)
}

// signInRefused is an SMTP sign-in the server refused.
func signInRefused(err error) bool {
	var se *smtp.Error
	return errors.As(err, &se) && se.Kind == smtp.KindAuthenticationFailed
}

// Renewal is how a DAV client of the account renews a bearer token its server refused (a 401):
// the token is dropped through the provider (as Graph's and SMTP's are) and the account's next one
// had; false when no renewed one is worth a try.
func (s *Service) Renewal(a model.Account) func(ctx context.Context, refused model.Secret) (model.Secret, bool) {
	return func(ctx context.Context, refused model.Secret) (model.Secret, bool) {
		if refused.IsZero() || !s.invalidate(a, refused) {
			return model.Secret{}, false
		}
		c, err := s.Credentials(ctx, a)
		if err != nil || c.AccessToken.IsZero() || c.AccessToken.Reveal() == refused.Reveal() {
			return model.Secret{}, false
		}
		return c.AccessToken, true
	}
}

// invalidate tells the account's provider the server refused token; whether a renewed one is
// worth a try.
func (s *Service) invalidate(a model.Account, token model.Secret) bool {
	p, ok := s.Providers.Provider(a.Provider)
	if !ok {
		return false
	}
	inv, ok := p.Tokens().(interface {
		Invalidate(model.AccountID, Resource, model.Secret) bool
	})
	return ok && inv.Invalidate(a.ID, ResourceMail, token)
}
