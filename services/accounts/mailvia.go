// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// MailViaFor is the mail type an account of the provider is given when it has none: the
// provider's (Servers().MailVia), IMAP when it gives none or is not in the build.
func (r *Registry) MailViaFor(id model.ProviderID) model.MailVia {
	p, ok := r.Provider(id)
	op, isOAuth := p.(OAuthProvider)
	if !ok || !isOAuth {
		return model.MailViaIMAP
	}
	return op.Servers().mailVia()
}

// DecideMailVia gives every account kept without a mail type (one kept before accounts had one)
// its provider's, once, and keeps it; an account that has one is left as it is. It runs before the
// mail is synced, so the type is what every sync goes by.
func (s *Service) DecideMailVia(ctx context.Context) error {
	all, err := s.Store.Accounts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range all {
		if a.MailVia != "" {
			continue
		}
		via := s.Providers.MailViaFor(a.Provider)
		err := s.Store.ChangeAccount(ctx, a.ID, func(current model.Account) (model.Account, error) {
			if current.MailVia == "" {
				current.MailVia = via
			}
			return current, nil
		})
		if err != nil && !errors.Is(err, store.ErrNoSuchAccount) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
