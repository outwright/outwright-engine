// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// phoneStartTLS is testdata/phone-starttls-accounts.json, written once by the phone's
// AccountsSetupPart: sam@example.org with IMAP and SMTP over STARTTLS and the phone's default
// signature.
func phoneStartTLS(t *testing.T) []byte {
	t.Helper()
	content, err := os.ReadFile("testdata/phone-starttls-accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// An account the phone wrote with STARTTLS comes here as one this daemon connects to.
func TestAPhoneWrittenSTARTTLSAccountIsUsableHere(t *testing.T) {
	here := newDevice(t)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), phoneStartTLS(t))
	if len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	a := accountsOf(t, here.store)[0]
	for _, e := range []model.Endpoint{a.IMAP, a.SMTP} {
		if _, ok := accounts.Endpoint(e); !ok {
			t.Errorf("endpoint %+v is not one this daemon connects to", e)
		}
	}
}

// An account added here over STARTTLS and the same one in the phone's file differ in nothing.
func TestAPhoneWrittenSTARTTLSAccountHasNoServersDifference(t *testing.T) {
	here := newDevice(t)
	a := model.NewAccount(model.NewAccountID(), "sam@example.org",
		model.Endpoint{Host: "imap.example.org", Port: 143, Security: "starttls"},
		model.Endpoint{Host: "smtp.example.org", Port: 587, Security: "starttls"})
	mustSave(t, here.store, a)
	part := receiver(here.store, here.secrets, receiverOptions{})
	for _, d := range part.Differences(context.Background(), phoneStartTLS(t)) {
		if d.Kind == DifferenceServers {
			t.Errorf("a servers difference: %+v", d)
		}
	}
}

// An export writes the security as the phone names it.
func TestAnExportWritesThePhonesSecurityNames(t *testing.T) {
	d := newDevice(t)
	a := passwordAccount("pat@example.org")
	a.IMAP.Security, a.SMTP.Security = "starttls", "plain-loopback"
	a.IMAP.Host, a.SMTP.Host = "localhost", "localhost"
	mustSave(t, d.store, a)
	content, err := d.accountsPart().Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"security":"startTLS"`, `"security":"plainLoopbackOnly"`} {
		if !strings.Contains(string(content), want) {
			t.Errorf("no %s in %s", want, content)
		}
	}
}

// A security the phone does not know makes the part one that cannot be read, as the engine's
// own names do (the phone never writes them).
func TestAnUnknownSecurityIsRefused(t *testing.T) {
	for _, security := range []string{"none", "starttls", "plain-loopback", "TLS"} {
		content := strings.ReplaceAll(string(phoneStartTLS(t)), `"security":"startTLS"`, `"security":"`+security+`"`)
		here := newDevice(t)
		r := importAll(receiver(here.store, here.secrets, receiverOptions{}), []byte(content))
		if len(r.Added) != 0 || len(accountsOf(t, here.store)) != 0 {
			t.Errorf("%s: added %+v", security, r)
		}
	}
}
