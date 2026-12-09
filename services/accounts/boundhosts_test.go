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

// boundDAVAccount is an account on example.org with its calendars and contacts on dav.example.org.
func boundDAVAccount() model.Account {
	a := model.NewAccount(model.NewAccountID(), "jk@example.org",
		model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}, model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.CalDAV, a.CardDAV = "https://dav.example.org/cal/", "https://dav.example.org/card/"
	return a
}

// given is whether the secret under the account's password key is given for a.
func given(t *testing.T, secrets *fake.Secrets, a model.Account) bool {
	t.Helper()
	v, ok, err := accounts.ReadSecret(secrets, accounts.PasswordKey(a.ID), a)
	if err != nil {
		t.Fatal(err)
	}
	return ok && v.Reveal() == "hunter2"
}

func TestSecretForAnotherDAVHostIsNotGiven(t *testing.T) {
	secrets := &fake.Secrets{}
	a := boundDAVAccount()
	if err := accounts.KeepSecret(secrets, accounts.PasswordKey(a.ID), a, model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	cal, card := a, a
	cal.CalDAV = "https://dav.example.net/cal/"
	card.CardDAV = "https://dav.example.net/card/"
	for name, other := range map[string]model.Account{"CalDAV": cal, "CardDAV": card} {
		if given(t, secrets, other) {
			t.Errorf("given for another %s host", name)
		}
	}
	if !given(t, secrets, a) {
		t.Error("not given for its own hosts")
	}
}

func TestADAVHostAddedLaterIsBoundOnlyOnTheAccountsDomain(t *testing.T) {
	secrets := &fake.Secrets{}
	a := boundDAVAccount()
	a.CalDAV, a.CardDAV = "", ""
	if err := accounts.KeepSecret(secrets, accounts.PasswordKey(a.ID), a, model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	// Found later off the domain (only the owner's yes puts one there, and it takes the secret
	// along): not given.
	off := a
	off.CalDAV = "https://dav.example.net/cal/"
	if given(t, secrets, off) {
		t.Error("given for a CalDAV host off the account's domain it was never kept for")
	}
	// Found later on the domain, as the engine fills one in itself: bound to it on first use.
	on := a
	on.CalDAV = "https://dav.example.org/cal/"
	if !given(t, secrets, on) {
		t.Fatal("not given for a CalDAV host found on the account's domain")
	}
	moved := on
	moved.CalDAV = "https://cal.example.org/"
	if given(t, secrets, moved) {
		t.Error("once bound, given for another CalDAV host")
	}
}

func TestAVersionOneRecordBindsTheDAVHostsOnFirstUse(t *testing.T) {
	secrets := &fake.Secrets{}
	a := boundDAVAccount()
	a.CalDAV = "https://dav.example.net/cal/"
	record := `{"v":1,"secret":"hunter2","imap":"imap.example.org","smtp":"smtp.example.org"}`
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(record)); err != nil {
		t.Fatal(err)
	}
	if !given(t, secrets, a) {
		t.Fatal("a record kept before the DAV hosts were bound is not given")
	}
	other := a
	other.CalDAV = "https://evil.example.net/cal/"
	if given(t, secrets, other) {
		t.Error("read once, it is not bound to the CalDAV host it was read for")
	}
}

func TestTheOwnersNewDAVAddressTakesThePasswordAlong(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	address := "https://dav.example.net/cal/"
	kept, err := h.service.Change(ctx, a.ID, accounts.Edit{CalDAV: &address})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := h.service.Credentials(ctx, kept.Account); err != nil || c.Password.Reveal() != imapserver.Password {
		t.Errorf("the owner's new CalDAV address: %v", err)
	}
	other := kept.Account
	other.CalDAV = "https://evil.example.net/cal/"
	if _, err := h.service.Credentials(ctx, other); !errors.Is(err, accounts.ErrNoPassword) {
		t.Errorf("another CalDAV address: %v", err)
	}
}
