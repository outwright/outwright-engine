// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// servers is a fake IMAP and SMTP server on loopback, and an account on them.
type servers struct {
	imap    *imapserver.Server
	smtp    *smtpserver.Server
	account model.Account
}

func startServers(t *testing.T) servers {
	t.Helper()
	i := imapserver.Start(t, imapserver.Options{})
	s := smtpserver.Start(t, smtpserver.Options{})
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: i.Host(), Port: i.Port(), Security: plain},
		model.Endpoint{Host: s.Host(), Port: s.Port(), Security: plain})
	return servers{imap: i, smtp: s, account: a}
}

func TestTheRightPasswordSignsInToBothServers(t *testing.T) {
	h := startServers(t)
	err := accounts.Check(context.Background(), h.account,
		accounts.Credential{Password: model.NewSecret(imapserver.Password)}, lineconn.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if n := h.imap.LoginAttempts(); n != 1 {
		t.Errorf("%d IMAP logins", n)
	}
	if n := h.smtp.AuthAttempts(); n != 1 {
		t.Errorf("%d SMTP sign-ins", n)
	}
	if n := len(h.smtp.Received()); n != 0 {
		t.Errorf("%d messages sent", n)
	}
}

func TestAWrongPasswordStopsAtIMAP(t *testing.T) {
	h := startServers(t)
	err := accounts.Check(context.Background(), h.account,
		accounts.Credential{Password: model.NewSecret("wrong-pass")}, lineconn.Options{})
	if !errors.Is(err, imap.ErrAuthenticationFailed) {
		t.Fatalf("err = %v", err)
	}
	if n := h.smtp.AuthAttempts(); n != 0 {
		t.Errorf("%d SMTP sign-ins", n)
	}
	if strings.Contains(err.Error(), "wrong-pass") {
		t.Errorf("the password is in the error: %v", err)
	}
}

func TestATokenSignsInWithXOAuth2(t *testing.T) {
	h := startServers(t)
	h.imap.AcceptToken("access-token", "")
	h.smtp.AcceptToken("access-token", smtpserver.User)
	err := accounts.Check(context.Background(), h.account,
		accounts.Credential{AccessToken: model.NewSecret("access-token")}, lineconn.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.imap.TokenAttempts(); len(got) != 1 || !got[0].Accepted {
		t.Errorf("IMAP token attempts %+v", got)
	}
	if got := h.smtp.TokenAttempts(); len(got) != 1 || !got[0].Accepted {
		t.Errorf("SMTP token attempts %+v", got)
	}
	if n := h.imap.LoginAttempts(); n != 0 {
		t.Errorf("%d password logins", n)
	}
}

func TestAnUnknownSecurityConnectsToNothing(t *testing.T) {
	h := startServers(t)
	a := h.account
	a.IMAP.Security = "none"
	err := accounts.Check(context.Background(), a,
		accounts.Credential{Password: model.NewSecret(imapserver.Password)}, lineconn.Options{})
	if !errors.Is(err, accounts.ErrUnknownSecurity) {
		t.Fatalf("err = %v", err)
	}
	if n := len(h.imap.SessionStarts()); n != 0 {
		t.Errorf("%d IMAP connections", n)
	}
	if n := h.smtp.AuthAttempts(); n != 0 {
		t.Errorf("%d SMTP sign-ins", n)
	}
}
