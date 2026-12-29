// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package accounts

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

// The servers accounts.signin takes for a new own-server account are the client's text: each is
// read or refused, and a server read names a host with no line break in it.
func FuzzOwnSignInServers(f *testing.F) {
	for _, seed := range [][4]string{
		{"imap.example.org:993", "smtp.example.org:465/starttls", "https://dav.example.org/", ""},
		{"[::1]:993", "127.0.0.1:25/plain-loopback", "", "https://dav.example.org/card/"},
		{"", "", "http://dav.example.org/", "not a url"},
		{"host:99999", "host:-1", "https://", "https://\r\n/"},
	} {
		f.Add(seed[0], seed[1], seed[2], seed[3])
	}
	f.Fuzz(func(t *testing.T, imap, smtp, calDAV, cardDAV string) {
		r, err := addRequest(map[string]string{"email": "me@example.org", "imap": imap, "smtp": smtp, "caldav": calDAV, "carddav": cardDAV})
		if err == nil {
			for _, e := range []*model.Endpoint{r.IMAP, r.SMTP} {
				if e != nil && (e.Host == "" || strings.ContainsAny(e.Host, "\r\n\x00")) {
					t.Fatalf("servers %q, %q read as %+v", imap, smtp, e)
				}
			}
		}
		for _, text := range []string{calDAV, cardDAV} {
			if got, err := accountservice.GivenDAV(text); err == nil && strings.ContainsAny(got, "\r\n\x00") {
				t.Fatalf("%q read as %q", text, got)
			}
		}
	})
}
