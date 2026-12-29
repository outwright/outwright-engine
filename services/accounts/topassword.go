// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// switchToPassword switches the account was, which signs in on its own server's page, back to the
// edit's password (its names and Use JMAP, where given, in the same write), all or nothing, in the
// account's turn (Change holds it): every server the account uses must take the password
// (passwordTaken), else a *CheckError (IMAP, SMTP) or *PasswordRefusedError (JMAP, calendars,
// contacts) and nothing changes. Then, in this order, the password is kept bound to the account's
// servers, the account becomes a password account in one store write (its OAuth let go, the offer
// to switch dismissed so the owner is not asked again, and its servers' offer kept as the sign-in
// it leaves was granted), and the refresh token goes. A stop between
// any two leaves a credential that works, never none: an account that signs in on its server's page
// with an unused password beside it, or a password account with an unused refresh token beside it,
// either leftover let go by the account's next daily check (letGoLeftover).
func (s *Service) switchToPassword(ctx context.Context, was model.Account, e Edit) (Kept, error) {
	if e.Password == nil {
		return Kept{}, ErrBlankPassword
	}
	secret := s.NormalizePassword(was.Provider, *e.Password)
	if secret.IsZero() {
		return Kept{}, ErrBlankPassword
	}
	toPassword := func(a *model.Account) {
		e.apply(a)
		a.Auth, a.OAuth = model.AuthPassword, nil
	}
	next := was
	toPassword(&next)
	if err := next.Validate(); err != nil {
		return Kept{}, err
	}
	if err := s.passwordTaken(ctx, next, secret); err != nil {
		return Kept{}, err
	}
	// Its servers offer the sign-in it leaves, as it was granted: the choice of it stays
	// (ServerSignIn) until the next daily check finds otherwise.
	found, err := json.Marshal(offerFound{At: s.now(), Scopes: slices.Clone(was.OAuth.Scopes)})
	if err != nil {
		return Kept{}, err
	}
	settings := map[string]string{store.SettingOAuthOffer: string(found)}
	if e.UseJMAP != nil {
		settings[store.SettingUseJMAP] = boolJSON(*e.UseJMAP)
	}
	if err := s.keepPassword(ctx, was.ID, secret); err != nil {
		return Kept{}, err
	}
	var kept model.Account
	stillOwn := true
	err = s.Store.ChangeAccountWith(ctx, was.ID, func(c model.Account) (model.Account, error) {
		if !UsesOAuthBearer(c) {
			stillOwn = false
			return c, ErrChangedMeanwhile
		}
		if !sameSides(c, was) {
			return c, ErrChangedMeanwhile
		}
		toPassword(&c)
		kept = c
		return c, nil
	}, settings)
	if err != nil {
		if stillOwn {
			// Still signed in on its server's page: the password kept for the switch goes again.
			_ = s.Secrets.Remove(PasswordKey(was.ID))
		}
		if errors.Is(err, store.ErrNoSuchAccount) {
			return Kept{}, errors.Join(ErrNoSuchAccount, err)
		}
		return Kept{}, err
	}
	// The tokens are forgotten first: a renewal writing a rotated refresh token finishes before
	// Forget returns, so the removal after it takes that one too.
	if p, ok := s.Providers.Provider(model.Standard); ok {
		if f, ok := p.Tokens().(interface{ Forget(model.AccountID) }); ok {
			f.Forget(was.ID)
		}
	}
	// A failure here leaves the refresh token for the account's next daily check to let go.
	_ = s.Secrets.Remove(RefreshKey(was.ID))
	// The JMAP session kept signs in with the token: the next use opens it again with the password.
	s.ForgetJMAP(was.ID)
	if err := s.Store.ForgetPushRetry(ctx, was.ID); err != nil {
		s.log().Warn("edit", "push_retry", "not forgotten", "err", err.Error())
	}
	_ = s.Store.ResetBlockPath(ctx, string(was.ID))
	if s.OAuthOfferChanged != nil {
		s.OAuthOfferChanged(was.ID)
	}
	return Kept{Account: kept, Was: was}, nil
}

// passwordTaken is whether every server the password account a uses takes the password: IMAP and
// SMTP (Check, a *CheckError when not), its JMAP session where its mail comes over JMAP, and its
// calendars' and contacts' servers where those are on (a *PasswordRefusedError naming the first
// that did not).
func (s *Service) passwordTaken(ctx context.Context, a model.Account, password model.Secret) error {
	c := Credential{Password: password}
	if err := Check(ctx, a, c, s.TLS); err != nil {
		return err
	}
	if a.MailVia == model.MailViaJMAP {
		host := a.IMAP.Host
		if s.JMAPHost != nil {
			host = s.JMAPHost(a)
		}
		if _, _, err := jmap.Open(ctx, s.JMAPHTTP, host, jmap.Auth{User: a.User, Password: password}); err != nil {
			return refusedBy(ctx, ServerJMAP, err)
		}
	}
	if calendarsOn(a) {
		if err := s.davTakes(ctx, CalDAV, a.CalDAV, a, c); err != nil {
			return refusedBy(ctx, SideCalendars, err)
		}
	}
	if contactsOn(a) {
		if err := s.davTakes(ctx, CardDAV, a.CardDAV, a, c); err != nil {
			return refusedBy(ctx, SideContacts, err)
		}
	}
	return nil
}

// refusedBy is the server's failure to take a password as a PasswordRefusedError: ctx's error when
// it ended, ErrServerUnreachable wrapped where the server could not be reached.
func refusedBy(ctx context.Context, server string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if unreachable(err) {
		err = fmt.Errorf("%w: %w", ErrServerUnreachable, err)
	}
	return &PasswordRefusedError{Server: server, Err: err}
}
