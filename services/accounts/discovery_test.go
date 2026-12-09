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
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

func discover(t *testing.T, r doh.Resolver, email string) accounts.Discovery {
	t.Helper()
	d, err := accounts.Discover(context.Background(), r, email)
	if err != nil {
		t.Fatalf("Discover(%q): %v", email, err)
	}
	return d
}

func TestDiscoveryUsesSRVThenTheUsualNames(t *testing.T) {
	r := &fakes.DoH{}
	r.SetSRV("_imaps._tcp.example.org",
		doh.SRV{Target: "backup.example.org.", Port: 993, Priority: 20},
		doh.SRV{Target: "mail.example.org.", Port: 993, Priority: 10})
	r.SetSRV("_submissions._tcp.example.org", doh.SRV{Target: "smtp.example.org.", Port: 465})
	r.SetSRV("_submission._tcp.plain.example", doh.SRV{Target: "relay.plain.example.", Port: 587})
	r.SetSRV("_imaps._tcp.none.example", doh.SRV{Target: ".", Port: 0})

	found := discover(t, r, "jk@Example.org")
	if found.IMAP != (model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}) {
		t.Errorf("IMAP = %+v", found.IMAP)
	}
	if found.SMTP != (model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"}) {
		t.Errorf("SMTP = %+v", found.SMTP)
	}
	if found.OutsideDomain || found.Guessed {
		t.Errorf("found = %+v", found)
	}

	plain := discover(t, r, "a@plain.example")
	if plain.IMAP != (model.Endpoint{Host: "imap.plain.example", Port: 993, Security: "tls"}) {
		t.Errorf("IMAP = %+v", plain.IMAP)
	}
	if plain.SMTP != (model.Endpoint{Host: "relay.plain.example", Port: 587, Security: "starttls"}) {
		t.Errorf("SMTP = %+v", plain.SMTP)
	}
	if !plain.Guessed {
		t.Error("an IMAP server named by no record is not said to be guessed")
	}

	// "." says the service is not offered: the usual names are tried instead.
	none := discover(t, r, "a@none.example")
	if none.IMAP != (model.Endpoint{Host: "imap.none.example", Port: 993, Security: "tls"}) {
		t.Errorf("IMAP = %+v", none.IMAP)
	}
	if none.SMTP != (model.Endpoint{Host: "smtp.none.example", Port: 465, Security: "tls"}) {
		t.Errorf("SMTP = %+v", none.SMTP)
	}
	if none.OutsideDomain || !none.Guessed {
		t.Errorf("none = %+v", none)
	}

	// Only the domain is ever asked about, never the mailbox name.
	asked := r.Asked()
	if len(asked) == 0 {
		t.Fatal("nothing was asked")
	}
	for _, name := range asked {
		if strings.Contains(name, "jk") || strings.Contains(name, "@") {
			t.Errorf("asked %q", name)
		}
	}
}

func TestServersOutsideTheDomainAreSaidToBe(t *testing.T) {
	r := &fakes.DoH{}
	r.SetSRV("_imaps._tcp.example.org", doh.SRV{Target: "imap.hoster.example.", Port: 993})
	r.SetSRV("_submissions._tcp.other.example", doh.SRV{Target: "smtp.hoster.example.", Port: 465})
	r.SetSRV("_imaps._tcp.sub.example", doh.SRV{Target: "mail.sub.example.", Port: 993})
	r.SetSRV("_submissions._tcp.sub.example", doh.SRV{Target: "x.mail.sub.example.", Port: 465})
	r.SetSRV("_imaps._tcp.evil.example", doh.SRV{Target: "notevil.example.", Port: 993})
	for email, want := range map[string]bool{
		"a@example.org": true, "a@other.example": true, "a@sub.example": false,
		// A name that merely ends in the same letters is another domain.
		"a@evil.example": true,
	} {
		if got := discover(t, r, email).OutsideDomain; got != want {
			t.Errorf("%s: OutsideDomain = %v", email, got)
		}
	}
}

func TestAnAddressWithoutAUsableDomainFindsNothing(t *testing.T) {
	for _, email := range []string{"nobody", "a@", "a@localhost", "a@exa mple.org", "a@-bad.example", "a@b..example", "a@b.example\r\nX"} {
		r := &fakes.DoH{}
		_, err := accounts.Discover(context.Background(), r, email)
		if !errors.Is(err, accounts.ErrNoDomain) {
			t.Errorf("%q: %v", email, err)
		}
		if len(r.Asked()) != 0 {
			t.Errorf("%q: asked %v", email, r.Asked())
		}
	}
}

func TestHostileSRVTargetsAreIgnored(t *testing.T) {
	r := &fakes.DoH{}
	r.SetSRV("_imaps._tcp.example.org",
		doh.SRV{Target: "evil host\r\n.example.", Port: 993},
		doh.SRV{Target: "mail.example.org", Port: 0})
	if host := discover(t, r, "jk@example.org").IMAP.Host; host != "imap.example.org" {
		t.Fatalf("IMAP host %q", host)
	}
}

func TestAResolverThatFailsIsTheUsualNames(t *testing.T) {
	r := &fakes.DoH{Err: errors.New("the network is down")}
	found := discover(t, r, "jk@example.org")
	if found.IMAP.Host != "imap.example.org" || found.SMTP.Host != "smtp.example.org" || !found.Guessed {
		t.Fatalf("found = %+v", found)
	}
}

func TestAnEndedContextEndsTheDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := accounts.Discover(ctx, &fakes.DoH{}, "jk@example.org"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
