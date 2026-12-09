// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"testing"

	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/gmail"
)

// accounts.provider names Gmail for a Gmail address, signing in with a password.
func TestTheProviderOfAGmailAddress(t *testing.T) {
	f := newSignInFixture(t)
	f.env.Accounts.Providers.Register(gmail.Provider{})
	res, err := f.run("accounts.provider", map[string]string{"email": "me@gmail.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.ProviderAnswer](t, res); got != (accountscmd.ProviderAnswer{Provider: "gmail"}) {
		t.Errorf("answer %+v", got)
	}
}

// accounts.discover answers Gmail's own servers and calendars and contacts for a Gmail address,
// and says it is Gmail's.
func TestDiscoverGivesGmailsServers(t *testing.T) {
	f := newChangeFixture(t)
	f.env.Accounts.Providers.Register(gmail.Provider{})
	res, err := f.run("accounts.discover", map[string]string{"email": "me@gmail.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.DiscoverAnswer](t, res)
	if got.Provider != "gmail" || got.IMAP != (accountscmd.Server{Host: "imap.gmail.com", Port: 993, Security: "tls"}) ||
		got.SMTP != (accountscmd.Server{Host: "smtp.gmail.com", Port: 465, Security: "tls"}) || got.Guessed ||
		got.CalDAV != "https://www.google.com/calendar/dav/me%40gmail.com/user/" ||
		got.CardDAV != "https://www.googleapis.com/carddav/v1/principals/me@gmail.com/" || len(got.Outside) != 0 {
		t.Errorf("found %+v", got)
	}
}

// A new app password set in the account's settings is kept as Google takes it: the spaces it is
// shown with, and a pasted line end, dropped.
func TestAGmailPasswordChangeDropsSpaces(t *testing.T) {
	f := newChangeFixture(t)
	f.env.Accounts.Providers.Register(gmail.Provider{})
	a := f.add(imapserver.Password, func(a *model.Account) { a.Provider = gmail.ID })
	f.oldPassword(a.ID)
	spaced := " " + imapserver.Password[:3] + " " + imapserver.Password[3:] + "\n"
	if _, err := f.run("accounts.set", password(a, spaced), nil); err != nil {
		t.Fatal(err)
	}
	if kept := f.kept(a.ID); kept != imapserver.Password {
		t.Errorf("kept %q", kept)
	}
}
