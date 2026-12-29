// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package accounts

import (
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

// accounts.set's params are the client's text: each edit is read or refused, a password read is
// never blank, a server read names a host with no line break in it, and an account that signs in on
// its own server's page takes a password alone, never its servers, user name or addresses with it.
func FuzzSetParams(f *testing.F) {
	for _, seed := range [][6]string{
		{"secret", "", "", "", "", ""},
		{" ", "imap.example.org:993", "", "", "", ""},
		{"x", "", "smtp.example.org:465/starttls", "someone", "", ""},
		{"", "[::1]:993", "127.0.0.1:25/plain-loopback", "", "https://dav.example.org/", "yes"},
		{"p\r\nw", "host:99999", "host:-1", "\x00", "https://\r\n/", "maybe"},
	} {
		f.Add(seed[0], seed[1], seed[2], seed[3], seed[4], seed[5])
	}
	own := model.Account{Provider: model.Standard, Auth: model.AuthOAuth, OAuth: &model.OAuthServer{Issuer: "https://auth.example.org"}}
	f.Fuzz(func(t *testing.T, password, imap, smtp, user, calDAV, useJMAP string) {
		params := map[string]string{}
		for name, v := range map[string]string{paramPassword: password, paramIMAP: imap, paramSMTP: smtp, paramUser: user,
			paramCalDAV: calDAV, paramUseJMAP: useJMAP} {
			if v != "" {
				params[name] = v
			}
		}
		c, err := editOf(params)
		if err != nil {
			return
		}
		if p := c.edit.Password; p != nil && strings.TrimSpace(p.Reveal()) == "" {
			t.Fatalf("password %q read as blank", password)
		}
		for _, e := range []*model.Endpoint{c.edit.IMAP, c.edit.SMTP} {
			if e != nil && (e.Host == "" || strings.ContainsAny(e.Host, "\r\n\x00")) {
				t.Fatalf("servers %q, %q read as %+v", imap, smtp, e)
			}
		}
		e := c.edit
		err = accountservice.CheckEdit(own, e)
		takesServers := e.User != nil || e.IMAP != nil || e.SMTP != nil || e.CalDAV != nil || e.CardDAV != nil
		switch {
		case takesServers && !errors.Is(err, accountservice.ErrProviderOwns):
			t.Fatalf("an own server's sign-in took %+v: %v", params, err)
		case !takesServers && err != nil:
			t.Fatalf("an own server's sign-in refused %+v: %v", params, err)
		}
	})
}
