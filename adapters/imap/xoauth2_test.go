// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// The tests of Tests/OutwrightIMAPTests/XOAuth2Tests.swift.

const token = "synthetic-access-token-1"

func tokenServer(t *testing.T, saslIR bool) (*imapserver.Server, *Client) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AcceptToken(token, "")
	s.OfferSASLIR(saslIR)
	return s, connected(t, s)
}

func hasInbox(t *testing.T, c *Client) {
	t.Helper()
	folders, err := c.ListFolders(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := folderBy(folders, func(f Folder) bool { return f.Path == "INBOX" }); !ok {
		t.Fatalf("no INBOX in %+v", folders)
	}
}

func accepted(attempts []fakes.TokenAttempt) []bool {
	var out []bool
	for _, a := range attempts {
		out = append(out, a.Accepted)
	}
	return out
}

func TestXOAuth2WithAndWithoutSASLIR(t *testing.T) {
	for _, saslIR := range []bool{true, false} {
		s, c := tokenServer(t, saslIR)
		if c.Capabilities()["SASL-IR"] != saslIR {
			t.Fatalf("SASL-IR %v: capabilities %v", saslIR, c.Capabilities())
		}
		if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret(token)); err != nil {
			t.Fatal(err)
		}
		hasInbox(t, c)
		a := s.TokenAttempts()
		if len(a) != 1 || a[0].InitialResponse != saslIR || !a[0].Accepted {
			t.Fatalf("SASL-IR %v: attempts %+v", saslIR, a)
		}
		if c.ResyncMode() != ResyncQResync {
			t.Fatalf("SASL-IR %v: resync %v after XOAUTH2", saslIR, c.ResyncMode())
		}
	}
}

func TestWrongTokenIsAuthenticationFailed(t *testing.T) {
	for _, saslIR := range []bool{true, false} {
		s, c := tokenServer(t, saslIR)
		if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret("expired-token")); kindOf(err) != KindAuthenticationFailed {
			t.Fatalf("got %v", err)
		}
		// The challenge was answered and the command ended: the connection is still in step.
		if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret(token)); err != nil {
			t.Fatal(err)
		}
		hasInbox(t, c)
		if got := accepted(s.TokenAttempts()); !slices.Equal(got, []bool{false, true}) {
			t.Fatalf("accepted %v", got)
		}
	}
}

func TestTokenNeverEchoed(t *testing.T) {
	_, c := tokenServer(t, true)
	wrong := "wrong-token-that-must-not-leak"
	err := c.AuthenticateXOAuth2(bg, imapserver.User, secret(wrong))
	if err == nil {
		t.Fatal("a wrong token signed in")
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if strings.Contains(fmt.Sprintf(format, err), wrong) {
			t.Fatalf("%s shows the token", format)
		}
	}
}

func TestLineBreaksNeverReachTheWire(t *testing.T) {
	s, c := tokenServer(t, true)
	if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret("abc\r\nA1 LOGOUT")); kindOf(err) != KindAuthenticationFailed {
		t.Fatalf("got %v", err)
	}
	if len(s.TokenAttempts()) != 0 {
		t.Fatalf("attempts %+v", s.TokenAttempts())
	}
	// CR, LF and NUL are taken out of the user before the string is built.
	if err := c.AuthenticateXOAuth2(bg, "jk@exa\r\nmple.org\x00", secret(token)); err != nil {
		t.Fatal(err)
	}
	if a := s.TokenAttempts(); len(a) != 1 || a[0].User != "jk@example.org" {
		t.Fatalf("attempts %+v", a)
	}
}

func TestXOAuth2NeedsTheServerToOfferIt(t *testing.T) {
	c := connected(t, imapserver.Start(t, imapserver.Options{}))
	if err := c.AuthenticateXOAuth2(bg, imapserver.User, secret(token)); kindOf(err) != KindExtensionMissing {
		t.Fatalf("got %v", err)
	}
}

func TestPasswordLoginUnchanged(t *testing.T) {
	_, c := tokenServer(t, true)
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	hasInbox(t, c)
}
