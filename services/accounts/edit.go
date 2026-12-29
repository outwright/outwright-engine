// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Edit is a change of an account's settings: each field given (non-nil) is set, and nothing else.
// The servers and DAV addresses are as the owner gave them, already read (an endpoint whose security
// is known, GivenDAV's address).
type Edit struct {
	// Label is what the account is called, DisplayName the name its mail goes out under, Initials
	// its badge's; blank gives back its own.
	Label, DisplayName, Initials *string
	// User is the user name both servers sign in with; blank is the address.
	User *string
	// IMAP and SMTP are the mail servers.
	IMAP, SMTP *model.Endpoint
	// CalDAV and CardDAV are the calendars' and contacts' addresses (ApplyDAVAddress).
	CalDAV, CardDAV *string
	// Password is the password to keep in place of the one kept.
	Password *model.Secret
	// UseJMAP is the owner's Use JMAP (SetUseJMAP), kept in the same write as the rest.
	UseJMAP *bool
}

// Kept is a change kept: the account as written, and as it was before.
type Kept struct {
	Account, Was model.Account
}

// Why a change was refused, nothing kept.
var (
	// ErrChangedMeanwhile is a change whose servers or user name were changed by something else
	// while it was checked: it was checked against what is no longer there.
	ErrChangedMeanwhile = errors.New("accounts: the account's servers or user name changed meanwhile")
	// ErrProviderOwns is a change of what a browser sign-in account's provider decides: its servers,
	// its user name, and where its calendars and contacts are.
	ErrProviderOwns = errors.New("accounts: the account's provider decides that")
	// ErrBlankPassword is a password given that is none, as the account's provider writes it.
	ErrBlankPassword = errors.New("accounts: the password given is none")
	// ErrSignsInInBrowser is a password given for an account that signs in in the browser.
	ErrSignsInInBrowser = errors.New("accounts: the account signs in in the browser and has no password")
)

// CheckEdit is whether the edit is one the account takes: an account that signs in in the browser
// has its servers, user name and DAV addresses from its provider, and no password, but one that signs
// in on its own server's page (UsesOAuthBearer) takes a password, which switches it back to one
// (switchToPassword); nil for one that signs in with a password.
func CheckEdit(a model.Account, e Edit) error {
	if a.Auth != model.AuthOAuth {
		return nil
	}
	if e.Password != nil && !UsesOAuthBearer(a) {
		return ErrSignsInInBrowser
	}
	if e.User != nil || e.IMAP != nil || e.SMTP != nil || e.CalDAV != nil || e.CardDAV != nil {
		return ErrProviderOwns
	}
	return nil
}

// apply is the edit made to a: each field given, and nothing else.
func (e Edit) apply(a *model.Account) {
	set := func(to *string, v *string) {
		if v != nil {
			*to = *v
		}
	}
	set(&a.Label, e.Label)
	set(&a.DisplayName, e.DisplayName)
	set(&a.Initials, e.Initials)
	if e.User != nil {
		a.User = *e.User
		if a.User == "" {
			a.User = a.Email
		}
	}
	if e.IMAP != nil {
		a.IMAP = *e.IMAP
	}
	if e.SMTP != nil {
		a.SMTP = *e.SMTP
	}
	if e.CalDAV != nil {
		ApplyDAVAddress(a, true, *e.CalDAV)
	}
	if e.CardDAV != nil {
		ApplyDAVAddress(a, false, *e.CardDAV)
	}
}

// restore is the edit undone: each field it names as was has it.
func (e Edit) restore(was model.Account) func(*model.Account) {
	return func(a *model.Account) {
		if e.Label != nil {
			a.Label = was.Label
		}
		if e.DisplayName != nil {
			a.DisplayName = was.DisplayName
		}
		if e.Initials != nil {
			a.Initials = was.Initials
		}
		if e.User != nil {
			a.User = was.User
		}
		if e.IMAP != nil {
			a.IMAP = was.IMAP
		}
		if e.SMTP != nil {
			a.SMTP = was.SMTP
		}
		if e.CalDAV != nil {
			a.CalDAV, a.CalDAVUnconfirmed, a.CalDAVOff = was.CalDAV, was.CalDAVUnconfirmed, was.CalDAVOff
		}
		if e.CardDAV != nil {
			a.CardDAV, a.CardDAVUnconfirmed, a.CardDAVOff = was.CardDAV, was.CardDAVUnconfirmed, was.CardDAVOff
		}
	}
}

// Change makes the edit to the account with the id, all or none, in the account's turn: a removal or
// another change waits for it, and it for them (or for ctx). Another user name, server or password is
// first checked once against the servers the edit leaves, with the password given or else the one
// kept; a refusal is a *CheckError, and nothing is kept. The edit is then written to the account as
// it is at that moment, so what was saved while the servers were checked (a signature, a sender
// address, the sync's findings) stays: unless its servers or user name moved meanwhile, which is
// ErrChangedMeanwhile, and an account removed meanwhile is ErrNoSuchAccount, never made anew. A new
// password, or the one kept when the servers change, is kept in Secrets last, bound to the servers
// written; when that fails the row is put back as it was, so the account
// never names servers only a password not kept was tried with.
func (s *Service) Change(ctx context.Context, id model.AccountID, e Edit) (Kept, error) {
	release, err := s.turn(ctx, id)
	if err != nil {
		return Kept{}, err
	}
	defer release()
	was, err := s.Store.Account(ctx, id)
	if errors.Is(err, store.ErrNoSuchAccount) {
		return Kept{}, errors.Join(ErrNoSuchAccount, err)
	}
	if err != nil {
		return Kept{}, err
	}
	if err := CheckEdit(was, e); err != nil {
		return Kept{}, err
	}
	if UsesOAuthBearer(was) && e.Password != nil {
		return s.switchToPassword(ctx, was, e)
	}
	next := was
	e.apply(&next)
	if err := next.Validate(); err != nil {
		return Kept{}, err
	}
	var secret model.Secret
	if e.Password != nil {
		if secret = s.NormalizePassword(was.Provider, *e.Password); secret.IsZero() {
			return Kept{}, ErrBlankPassword
		}
	}
	// The password goes along to the servers the owner gave: it is kept bound to them.
	rebind := e.Password != nil || !sameServers(was, next)
	if rebind {
		c := Credential{Password: secret}
		if e.Password == nil {
			// The password kept is bound to the servers the account leaves: read for them.
			if c, err = s.Credentials(ctx, was); err != nil {
				return Kept{}, err
			}
			secret = c.Password
		}
		if err := Check(ctx, next, c, s.TLS); err != nil {
			return Kept{}, err
		}
	}
	var settings, before map[string]string
	if e.UseJMAP != nil {
		used, err := s.UseJMAP(ctx, id)
		if err != nil {
			return Kept{}, err
		}
		settings = map[string]string{store.SettingUseJMAP: boolJSON(*e.UseJMAP)}
		before = map[string]string{store.SettingUseJMAP: boolJSON(used)}
	}
	kept, err := s.write(ctx, id, was, e.apply, settings)
	if err != nil {
		return Kept{}, err
	}
	if rebind && next.Auth == model.AuthPassword {
		if err := s.keepPassword(ctx, id, secret); err != nil {
			if _, back := s.write(ctx, id, kept, e.restore(was), before); back != nil {
				err = errors.Join(err, fmt.Errorf("accounts: putting the account back: %w", back))
			}
			return Kept{}, err
		}
		// The JMAP session kept signs in with the old password or servers: the next use opens it
		// again.
		s.ForgetJMAP(id)
		// Push renewal's refusals and waits were the old password's: push is made again at once.
		if err := s.Store.ForgetPushRetry(ctx, id); err != nil {
			s.log().Warn("edit", "push_retry", "not forgotten", "err", err.Error())
		}
	} else if !sameDAVHosts(was, kept) {
		// The owner's new CalDAV or CardDAV address: the secrets kept go along to it.
		if err := s.CarrySecrets(was, kept); err != nil {
			if _, back := s.write(ctx, id, kept, e.restore(was), before); back != nil {
				err = errors.Join(err, fmt.Errorf("accounts: putting the account back: %w", back))
			}
			return Kept{}, err
		}
	}
	if rebind || e.UseJMAP != nil {
		// Other servers, another sign-in or another protocol may filter where the old did not:
		// the blocked senders' path is looked for again on the next flush. The edit stands either
		// way; the path found before keeps working until then.
		_ = s.Store.ResetBlockPath(ctx, string(id))
	}
	return Kept{Account: kept, Was: was}, nil
}

// write makes edit to the account as it is now, with the settings in the same write, unless its
// servers or user name are no longer those of expected (ErrChangedMeanwhile), and answers it as kept.
func (s *Service) write(ctx context.Context, id model.AccountID, expected model.Account, edit func(*model.Account),
	settings map[string]string) (model.Account, error) {
	var kept model.Account
	err := s.Store.ChangeAccountWith(ctx, id, func(current model.Account) (model.Account, error) {
		if !sameServers(current, expected) {
			return current, ErrChangedMeanwhile
		}
		edit(&current)
		kept = current
		return current, nil
	}, settings)
	if errors.Is(err, store.ErrNoSuchAccount) {
		return model.Account{}, errors.Join(ErrNoSuchAccount, err)
	}
	return kept, err
}

// keepPassword keeps the account's password, bound to its servers as they are now, the account
// still being there: a password is never kept for an account removed.
func (s *Service) keepPassword(ctx context.Context, id model.AccountID, secret model.Secret) error {
	a, err := s.Store.Account(ctx, id)
	if err != nil {
		return err
	}
	if err := KeepSecret(s.Secrets, PasswordKey(id), a, secret); err != nil {
		return fmt.Errorf("accounts: keeping the password: %w", err)
	}
	return nil
}

// sameDAVHosts is whether two versions of an account send its secret to the same CalDAV and
// CardDAV hosts.
func sameDAVHosts(a, b model.Account) bool {
	return sameHost(davHost(a.CalDAV), davHost(b.CalDAV)) && sameHost(davHost(a.CardDAV), davHost(b.CardDAV))
}

// sameServers is whether two versions of an account sign in to the same servers as the same user.
func sameServers(a, b model.Account) bool {
	return a.IMAP == b.IMAP && a.SMTP == b.SMTP && a.User == b.User
}

// ApplyDAVAddress sets the account's CalDAV (calendars) or CardDAV address to the one the owner
// typed, already read (GivenDAV): an address, or "" for none. It replaces any address waiting for
// the owner's yes. Blank where the side had an address (HadDAVAddress) turns it off, and what it
// held here goes with its unsent changes (the server keeps them) once its syncers are told; blank
// where none ever was leaves it on, so one is looked for.
func ApplyDAVAddress(a *model.Account, calendars bool, address string) {
	off := address == "" && HadDAVAddress(*a, calendars)
	if calendars {
		a.CalDAV, a.CalDAVUnconfirmed, a.CalDAVOff = address, "", off
		return
	}
	a.CardDAV, a.CardDAVUnconfirmed, a.CardDAVOff = address, "", off
}

// HadDAVAddress is whether the account's calendars (CalDAV) or contacts (CardDAV) have an address in
// use, one waiting for the owner's yes, or are off: what a blank address turns off.
func HadDAVAddress(a model.Account, calendars bool) bool {
	if calendars {
		return a.CalDAV != "" || a.CalDAVUnconfirmed != "" || a.CalDAVOff
	}
	return a.CardDAV != "" || a.CardDAVUnconfirmed != "" || a.CardDAVOff
}
