// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package gmail_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
)

var (
	_ accounts.PasswordProvider = gmail.Provider{}
	_ accounts.Claimer          = gmail.Provider{}
)

// TestGmailProvider is Gmail and Workspace as a provider: its domains, a Workspace domain claimed by
// its MX records, the preset servers, the password normalised and who keeps the records.
func TestGmailProvider(t *testing.T) {
	if !t.Run("knows its consumer domains and no others", func(t *testing.T) {
		p := gmail.Provider{}
		for _, email := range []string{"me@gmail.com", "Me@GoogleMail.com", "  me@gmail.com "} {
			if !p.Knows(email) {
				t.Errorf("Knows(%q) = false", email)
			}
		}
		for _, email := range []string{"me@example.org", "me@gmail.com.example.org", "gmail.com", ""} {
			if p.Knows(email) {
				t.Errorf("Knows(%q) = true", email)
			}
		}
	}) {
		return
	}
	if !t.Run("claims a Workspace domain by its MX records", func(t *testing.T) {
		ctx := context.Background()
		r := &fakes.DoH{}
		r.SetMX("example.org", doh.MX{Host: "aspmx.l.google.com.", Preference: 1},
			doh.MX{Host: "alt1.aspmx.l.google.com.", Preference: 5})
		r.SetMX("example.net", doh.MX{Host: "aspmx.l.google.com.", Preference: 1},
			doh.MX{Host: "mx.example.net.", Preference: 1})
		r.SetMX("example.com", doh.MX{Host: "aspmx.l.googlemail.com.", Preference: 10})
		p := gmail.Provider{}
		if !p.Claims(ctx, r, "me@example.org") {
			t.Error("a domain whose mail goes to Google is not claimed")
		}
		if !p.Claims(ctx, r, "me@example.com") {
			t.Error("googlemail.com exchangers are not claimed")
		}
		if p.Claims(ctx, r, "me@example.net") {
			t.Error("a domain whose mail also goes elsewhere is claimed")
		}
		if p.Claims(ctx, r, "me@example.edu") {
			t.Error("a domain without MX records is claimed")
		}
		if !p.Claims(ctx, &fakes.DoH{}, "me@gmail.com") {
			t.Error("gmail.com is not claimed without a lookup")
		}
	}) {
		return
	}
	if !t.Run("the preset gives the servers", func(t *testing.T) {
		got := gmail.Provider{}.Preset("  Me@Example.org ")
		want := accounts.PresetServers{
			IMAP:    model.Endpoint{Host: "imap.gmail.com", Port: 993, Security: "tls"},
			SMTP:    model.Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "tls"},
			CalDAV:  "https://www.google.com/calendar/dav/me%40example.org/user/",
			CardDAV: "https://www.googleapis.com/carddav/v1/principals/me@example.org/",
		}
		if got != want {
			t.Errorf("Preset = %+v\nwant     %+v", got, want)
		}
	}) {
		return
	}
	if !t.Run("a pasted app password is normalised", func(t *testing.T) {
		got := gmail.Provider{}.NormalizePassword(model.NewSecret(" abcd efgh\tijkl mnop\n"))
		if got.Reveal() != "abcdefghijklmnop" {
			t.Errorf("password = %q", got.Reveal())
		}
	}) {
		return
	}
	if !t.Run("owns its consumer domains", func(t *testing.T) {
		p := gmail.Provider{}
		for address, want := range map[string]bool{
			"a@gmail.com": false, "a@GoogleMail.com": false, "a@example.org": true, "a@work.example.org": true,
		} {
			if got := p.OwnerKeepsRecords(model.Account{}, address); got != want {
				t.Errorf("OwnerKeepsRecords(%q) = %v", address, got)
			}
		}
	}) {
		return
	}
}
