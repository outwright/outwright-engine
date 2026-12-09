// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
)

// gmailHarness is a harness whose address's domain sends its mail to Google, with the Gmail
// provider registered on the fakes in place of Google's servers.
func gmailHarness(t *testing.T) (harness, *fakes.DoH) {
	t.Helper()
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetMX("example.org", doh.MX{Host: "aspmx.l.google.com.", Preference: 1})
	h.service.DoH = r
	h.service.Providers.Register(gmail.Provider{IMAP: h.account.IMAP, SMTP: h.account.SMTP,
		CalDAV: "https://dav.example.org/cal/", CardDAV: "https://dav.example.org/card/"})
	return h, r
}

func TestAddGmailUsesItsServers(t *testing.T) {
	h, r := gmailHarness(t)
	a, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret(" " + imapserver.Password + "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != gmail.ID || a.Auth != model.AuthPassword || a.IMAP != h.account.IMAP || a.SMTP != h.account.SMTP {
		t.Errorf("account = %+v", a)
	}
	if a.CalDAV != "https://dav.example.org/cal/" || a.CardDAV != "https://dav.example.org/card/" {
		t.Errorf("DAV = %q, %q", a.CalDAV, a.CardDAV)
	}
	for _, name := range r.Asked() {
		if strings.HasPrefix(name, "_") {
			t.Errorf("looked up %q", name)
		}
	}
	got, ok, err := accounts.ReadSecret(h.secrets, accounts.PasswordKey(a.ID), a)
	if err != nil || !ok || got.Reveal() != imapserver.Password {
		t.Errorf("password kept: %q, %v, %v", got.Reveal(), ok, err)
	}
}

func TestAddGmailRefusedPasswordKeepsNothing(t *testing.T) {
	h, _ := gmailHarness(t)
	_, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret("wrong"),
	})
	if err == nil {
		t.Fatal("a wrong app password was taken")
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts kept: %+v", all)
	}
}

func TestDiscoverAnswersGmailsServers(t *testing.T) {
	h, _ := gmailHarness(t)
	d, provider, err := h.service.DiscoverFor(context.Background(), imapserver.User)
	if err != nil {
		t.Fatal(err)
	}
	if provider != gmail.ID || d.IMAP != h.account.IMAP || d.SMTP != h.account.SMTP || d.Guessed || d.OutsideDomain {
		t.Errorf("discovery = %+v, %q", d, provider)
	}
}

// An address whose domain does not say it is Gmail's (its mail goes through a filter first) is
// added as Gmail's when the owner chose Gmail.
func TestAddAsAChosenPasswordProvider(t *testing.T) {
	h, r := gmailHarness(t)
	r.SetMX("example.org", doh.MX{Host: "mx.filter.example.net.", Preference: 1})
	a, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret(imapserver.Password), Provider: gmail.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != gmail.ID || a.IMAP != h.account.IMAP {
		t.Errorf("account = %+v", a)
	}
}

// Servers the owner typed are used as typed, whoever the domain's mail goes to.
func TestAddWithServersGivenIsTheOwnServer(t *testing.T) {
	h, _ := gmailHarness(t)
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if a.Provider != model.Standard {
		t.Errorf("provider %q", a.Provider)
	}
}

// A provider named for the add that is no password provider of this build adds nothing.
func TestAddAsAnUnknownProviderAddsNothing(t *testing.T) {
	h, _ := gmailHarness(t)
	_, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret(imapserver.Password), Provider: "elsewhere",
	})
	if !errors.Is(err, accounts.ErrNoSuchPasswordProvider) {
		t.Fatalf("err = %v", err)
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts kept: %+v", all)
	}
}
