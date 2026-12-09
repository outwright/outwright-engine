// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
)

// The tests of Tests/OutwrightSMTPTests/XOAuth2Tests.swift.

const token = "synthetic-access-token-1"

func withToken(t *testing.T) *smtpserver.Server {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.AcceptToken(token, "jk@example.org")
	return s
}

func bearer(tok string) Credential { return Credential{AccessToken: model.NewSecret(tok)} }

func TestXOAuth2Sends(t *testing.T) {
	s := withToken(t)
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, bearer(token)); err != nil {
		t.Fatal(err)
	}
	a := s.TokenAttempts()
	if len(s.Received()) != 1 || len(a) != 1 || !a[0].Accepted {
		t.Fatalf("attempts %+v", a)
	}
	if err := SignIn(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", bearer(token)); err != nil {
		t.Fatal(err)
	}
}

func TestWrongTokenFailsAuthentication(t *testing.T) {
	s := withToken(t)
	wrong := "expired-token-must-not-leak"
	err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, bearer(wrong))
	if kind(err) != KindAuthenticationFailed || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), wrong) {
		t.Fatalf("got %v", err)
	}
	a := s.TokenAttempts()
	if len(s.Received()) != 0 || len(a) != 1 || a[0].Accepted {
		t.Fatalf("attempts %+v", a)
	}
}

func TestLineBreakInTokenIsRefusedBeforeSending(t *testing.T) {
	s := withToken(t)
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, bearer("abc\r\nMAIL FROM:<x@example.org>")); kind(err) != KindAuthenticationFailed {
		t.Fatalf("got %v", err)
	}
	if len(s.TokenAttempts()) != 0 || len(s.Received()) != 0 {
		t.Fatal("something was sent")
	}
}

func TestPasswordPathUnchanged(t *testing.T) {
	s := withToken(t)
	for range 2 {
		if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret")); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Received()) != 2 || len(s.TokenAttempts()) != 0 {
		t.Fatal("wrong")
	}
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("wrong")); kind(err) != KindAuthenticationFailed {
		t.Fatalf("got %v", err)
	}
}

// A refused sign-in carries the reply's enhanced status code (RFC 3463, as RFC 2034 sends it), never
// the server's words, which may repeat the token.
func TestARefusedSignInCarriesItsEnhancedStatusCode(t *testing.T) {
	for reply, want := range map[string]string{
		"535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox. " + token: "5.7.139",
		"535 Authentication failed " + token: "",
		"535 5.7.x not a code":               "",
		"535-5.7.139 Authentication unsuccessful\r\n535 5.7.139 SmtpClientAuthentication is disabled " + token: "5.7.139",
	} {
		s := smtpserver.Start(t, smtpserver.Options{AuthRefusal: reply})
		s.AcceptToken(token, "jk@example.org")
		err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, bearer(token))
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindAuthenticationFailed || e.Status != want {
			t.Fatalf("%q: got %#v", reply, err)
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), token) {
			t.Fatalf("%q: the server's words are in the error", reply)
		}
	}
}

// A refused token's final reply, after its error challenge is answered, carries its enhanced
// status code too; a connection gone instead of that reply is a network failure, not a refusal.
func TestATokensFinalReplyCarriesItsCodeAndADropIsNoRefusal(t *testing.T) {
	s := smtpserver.Start(t, smtpserver.Options{RefuseTokensWith: "535 5.7.139 Authentication unsuccessful"})
	s.AcceptToken(token, "jk@example.org")
	var e *Error
	if err := sendTo(s, message, "jk@example.org", []string{"a@example.org"}, bearer("stale")); !errors.As(err, &e) ||
		e.Kind != KindAuthenticationFailed || e.Status != "5.7.139" {
		t.Fatalf("got %#v", err)
	}
	gone := smtpserver.Start(t, smtpserver.Options{DropAfterChallenge: true})
	gone.AcceptToken(token, "jk@example.org")
	if err := sendTo(gone, message, "jk@example.org", []string{"a@example.org"}, bearer("stale")); !errors.As(err, &e) || e.Kind != KindNet {
		t.Fatalf("got %#v", err)
	}
}
