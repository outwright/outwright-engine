// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// repointed is the account with its servers' hosts changed behind the engine's back, as in a copy
// of the store with another host written in.
func repointed(a model.Account, imapHost, smtpHost string) model.Account {
	a.IMAP.Host, a.SMTP.Host = imapHost, smtpHost
	return a
}

func TestSecretForAnotherHostIsNotGiven(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	for _, other := range []model.Account{
		repointed(a, "imap.example.org", a.SMTP.Host),
		repointed(a, a.IMAP.Host, "smtp.example.org"),
	} {
		if _, err := h.service.Credentials(ctx, other); !errors.Is(err, accounts.ErrNoPassword) {
			t.Errorf("servers %s, %s: %v", other.IMAP.Host, other.SMTP.Host, err)
		}
	}
	if c, err := h.service.Credentials(ctx, a); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Fatalf("its own servers: %v", err)
	}

	// A refresh token: no access token is renewed for other servers.
	o := newOAuth(t)
	if _, err := o.source().AccessToken(ctx, repointed(o.account, "imap.example.net", o.account.SMTP.Host), accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("a refresh token for other servers: %v", err)
	}
	if _, err := o.source().AccessToken(ctx, o.account, accounts.ResourceMail); err != nil {
		t.Errorf("its own servers: %v", err)
	}
}

func TestUnboundSecretIsBoundOnFirstUse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	// As a release before binding kept it: the password alone.
	if err := h.secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	if c, err := h.service.Credentials(ctx, a); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Fatalf("a password kept before binding: %v", err)
	}
	if _, err := h.service.Credentials(ctx, repointed(a, "imap.example.org", "smtp.example.org")); !errors.Is(err, accounts.ErrNoPassword) {
		t.Errorf("once read, it is bound to the servers it was read for: %v", err)
	}
	if c, err := h.service.Credentials(ctx, a); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Errorf("read again: %v", err)
	}

	// A refresh token kept before binding renews as before, and is bound by it.
	secrets := &fake.Secrets{}
	o := newOAuth(t)
	if err := secrets.Set(accounts.RefreshKey(o.account.ID), o.signIn.Refresh); err != nil {
		t.Fatal(err)
	}
	if _, err := o.tokens(secrets).AccessToken(ctx, o.account, accounts.ResourceMail); err != nil {
		t.Fatalf("a refresh token kept before binding: %v", err)
	}
	if _, err := o.tokens(secrets).AccessToken(ctx, repointed(o.account, "imap.example.net", "smtp.example.net"), accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("renewed, it is bound: %v", err)
	}
}

func TestChangedServersTakeThePasswordAlong(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	other := imapserver.Start(t, imapserver.Options{})
	at := a.IMAP
	at.Host, at.Port = "localhost", other.Port()
	kept, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := h.service.Credentials(ctx, kept.Account); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Errorf("the owner's new servers: %v", err)
	}
	if _, err := h.service.Credentials(ctx, a); !errors.Is(err, accounts.ErrNoPassword) {
		t.Errorf("the servers left: %v", err)
	}
}

// readSecretSeeds are FuzzReadSecret's seeds, run as unit cases by TestReadSecretSeeds.
func readSecretSeeds(_ testing.TB, add func(held string)) {
	add(`{"v":1,"secret":"s","imap":"h","smtp":"h"}`)
	add(`{"v":2}`)
	add(`{`)
	add("hunter2")
}

func TestReadSecretSeeds(t *testing.T) {
	readSecretSeeds(t, func(held string) { checkReadSecret(t, held) })
}

func checkReadSecret(t *testing.T, held string) {
	secrets := &fake.Secrets{}
	a := model.NewAccount(model.NewAccountID(), "a@example.org", model.Endpoint{Host: "h"}, model.Endpoint{Host: "h"})
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(held)); err != nil {
		t.Skip()
	}
	_, _, _ = accounts.ReadSecret(secrets, accounts.PasswordKey(a.ID), a)
}
