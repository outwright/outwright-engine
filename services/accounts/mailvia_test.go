// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// An account kept before accounts kept their mail type is given its provider's, once: IMAP when
// its provider gives none or is not in the build. One that has a type keeps it.
func TestDecideMailViaDecidesOnceForAccountsWithout(t *testing.T) {
	h := newSignIn(t).withMailVia(model.MailViaGraph, "")
	ctx := context.Background()
	stored := func(email string, provider model.ProviderID, via model.MailVia) model.Account {
		t.Helper()
		a := model.NewAccount(model.NewAccountID(), email, h.account.IMAP, h.account.SMTP)
		a.Provider, a.MailVia = provider, via
		if provider != model.Standard {
			a.Auth = model.AuthOAuth
		}
		if err := h.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	undecided := stored("a@example.org", testProvider, "")
	elsewhere := stored("b@example.org", "not-in-this-build", "")
	own := stored("c@example.org", model.Standard, "")
	kept := stored("d@example.org", testProvider, model.MailViaIMAP)
	check := func(when string) {
		t.Helper()
		if err := h.service.DecideMailVia(ctx); err != nil {
			t.Fatal(err)
		}
		for a, want := range map[model.AccountID]model.MailVia{
			undecided.ID: model.MailViaGraph, elsewhere.ID: model.MailViaIMAP, own.ID: model.MailViaIMAP, kept.ID: model.MailViaIMAP,
		} {
			got, err := h.service.Store.Account(ctx, a)
			if err != nil || got.MailVia != want {
				t.Errorf("%s: %s is %q, not %q (%v)", when, got.Email, got.MailVia, want, err)
			}
		}
	}
	check("decided")
	// Decided once: the provider bringing mail otherwise later changes none of them.
	h = h.withMailVia(model.MailViaIMAP, "")
	check("again")
}
