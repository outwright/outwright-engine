// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// DefaultSignature is the daemon's own default signature: what an account added here gets, and
// what replaces a default an account still carries. It is this computer's alone; a setup never
// moves it. "" until the owner sets one.
func (s *Service) DefaultSignature(ctx context.Context) (string, error) {
	return s.Store.DefaultSignature(ctx)
}

// SetDefaultSignature makes text the daemon's default signature (DefaultSignature.swift): the
// accounts still carrying the earlier default, in any white space, get the new one, and the first
// time a default is set the accounts without a signature get it, once, so a signature the owner
// clears afterwards stays cleared. An account marked as carrying the default (SignatureIsDefault)
// gets it too, and every account given it is marked. A signature the owner wrote is never touched.
func (s *Service) SetDefaultSignature(ctx context.Context, text string) error {
	old, err := s.Store.DefaultSignature(ctx)
	if err != nil {
		return err
	}
	filled, _, err := s.Store.Setting(ctx, store.SettingSignaturesFilled)
	if err != nil {
		return err
	}
	if err := s.Store.SetDefaultSignature(ctx, text); err != nil {
		return err
	}
	list, err := s.Store.Accounts(ctx)
	if err != nil {
		return err
	}
	old, fill := trimmed(old), filled != "true" && trimmed(text) != ""
	for _, a := range list {
		if err := s.giveDefault(ctx, a.ID, text, old, fill); err != nil && !errors.Is(err, store.ErrNoSuchAccount) {
			return err
		}
	}
	if fill {
		return s.Store.SetSetting(ctx, store.SettingSignaturesFilled, "true")
	}
	return nil
}

// giveDefault gives the account the default signature text when it carries the earlier one (old),
// is marked as carrying the default, or has none and the first default fills it (fill); what it
// carries is read in the write that changes it, so a signature the owner wrote meanwhile stays.
func (s *Service) giveDefault(ctx context.Context, id model.AccountID, text, old string, fill bool) error {
	wasFilled, _, err := s.Store.AccountSetting(ctx, id, store.SettingSignatureFilled)
	if err != nil {
		return err
	}
	var markFilled, unmark bool
	err = s.Store.ChangeAccount(ctx, id, func(a model.Account) (model.Account, error) {
		mine := trimmed(a.Signature)
		markFilled, unmark = false, false
		switch {
		case !a.SignatureIsDefault && (old == "" || mine != old) && (!fill || mine != ""):
			return a, errUnchanged
		case fill && !a.SignatureIsDefault && mine == "":
			// One without a signature the first default fills is told apart, so clearing the
			// default leaves it without one again rather than with the daemon's own wording.
			markFilled = true
		case trimmed(text) == "" && wasFilled == "true":
			unmark = true
			a.Signature, a.SignatureIsDefault = "", false
			return a, nil
		}
		a.Signature, a.SignatureIsDefault = text, true
		return a, nil
	})
	switch {
	case errors.Is(err, errUnchanged):
		return nil
	case err != nil:
		return err
	case markFilled:
		return s.Store.SetAccountSetting(ctx, id, store.SettingSignatureFilled, "true")
	case unmark:
		return s.Store.ClearAccountSetting(ctx, id, store.SettingSignatureFilled)
	}
	return nil
}

// errUnchanged is an edit that changes nothing: nothing is written.
var errUnchanged = errors.New("accounts: nothing to change")

// SetSignature is the account's own signature, used by the next message written from it; ""
// is none. It is the owner's, so the account no longer carries the default.
func (s *Service) SetSignature(ctx context.Context, id model.AccountID, text string) error {
	if _, err := s.Store.Account(ctx, id); err != nil {
		return err
	}
	if err := s.Store.ClearAccountSetting(ctx, id, store.SettingSignatureFilled); err != nil {
		return err
	}
	return s.Store.ChangeAccount(ctx, id, func(a model.Account) (model.Account, error) {
		a.Signature, a.SignatureIsDefault = text, false
		return a, nil
	})
}

// signatureForNew is the signature an account added here starts with: the daemon's default.
func (s *Service) signatureForNew(ctx context.Context) string {
	text, err := s.Store.DefaultSignature(ctx)
	if err != nil {
		return ""
	}
	return text
}

func trimmed(text string) string { return strings.TrimFunc(text, unicode.IsSpace) }
