// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// oneAccount is a device with one account and its secret.
func oneAccount(t testing.TB, a model.Account, password string) *device {
	t.Helper()
	d := newDevice(t)
	mustSave(t, d.store, a)
	if a.Auth == model.AuthPassword {
		mustSet(t, d.secrets, accounts.PasswordKey(a.ID), password)
	} else {
		mustSet(t, d.secrets, accounts.RefreshKey(a.ID), "refresh-1")
	}
	return d
}

func exportPart(t testing.TB, p Part) []byte {
	t.Helper()
	content, err := p.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// movedAccount is the account as on the other device: moved to new servers, with another user name.
func movedAccount(a model.Account) model.Account {
	a.ID = model.NewAccountID()
	a.IMAP = model.Endpoint{Host: "imap.new.example.org", Port: 993, Security: "tls"}
	a.SMTP = model.Endpoint{Host: "smtp.new.example.org", Port: 587, Security: "starttls"}
	a.User = "pat"
	return a
}

func TestAServerDifferenceIsReported(t *testing.T) {
	here := oneAccount(t, passwordAccount("pat@example.org"), "hunter2")
	content := exportPart(t, oneAccount(t, movedAccount(accountsOf(t, here.store)[0]), "hunter2").accountsPart())

	ds := here.accountsPart().Differences(context.Background(), content)

	if len(ds) != 1 || ds[0].Kind != DifferenceServers || ds[0].ID != "servers:pat@example.org" ||
		ds[0].Label != "pat@example.org" || ds[0].State == "" {
		t.Errorf("differences %+v", ds)
	}
	// The two sides are summarised for the question, and they hold no secret.
	if ds[0].Here == "" || ds[0].There == "" || ds[0].Here == ds[0].There {
		t.Errorf("summaries %q %q", ds[0].Here, ds[0].There)
	}
}

func TestTheSameServersAreNoDifference(t *testing.T) {
	here := oneAccount(t, passwordAccount("pat@example.org"), "hunter2")
	same := accountsOf(t, here.store)[0]
	same.ID = model.NewAccountID()
	content := exportPart(t, oneAccount(t, same, "hunter2").accountsPart())

	if ds := here.accountsPart().Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
}

func TestServersReplacedKeepTheRest(t *testing.T) {
	account := passwordAccount("pat@example.org")
	here := oneAccount(t, account, "hunter2")
	other := movedAccount(account)
	content := exportPart(t, oneAccount(t, other, "other").accountsPart())

	_ = importAll(here.accountsPart(), content)
	if got := accountsOf(t, here.store)[0].IMAP; got != account.IMAP {
		t.Errorf("kept servers taken: %+v", got)
	}

	r := importAll(here.accountsPart(), content, "servers:pat@example.org")

	want := account
	want.IMAP, want.SMTP, want.User = other.IMAP, other.SMTP, other.User
	if got := accountsOf(t, here.store); !reflect.DeepEqual(got, []model.Account{want}) {
		t.Errorf("accounts %+v", got)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(account.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}
}

func TestAnotherProviderIsNoServerDifference(t *testing.T) {
	here := oneAccount(t, setupAccount("olle@example.org", model.AuthOAuth, cloud), "")
	there := movedAccount(accountsOf(t, here.store)[0])
	there.Provider = model.Standard
	there.Auth = model.AuthPassword
	content := exportPart(t, oneAccount(t, there, "hunter2").accountsPart())

	for _, d := range here.accountsPart().Differences(context.Background(), content) {
		if d.Kind == DifferenceServers {
			t.Errorf("difference %+v", d)
		}
	}
}

// A host name is the same in any case (RFC 4343); a user name is the server's to compare.
func TestAHostInAnotherCaseIsNoServerDifference(t *testing.T) {
	account := passwordAccount("pat@example.org")
	here := oneAccount(t, account, "hunter2")
	there := account
	there.ID = model.NewAccountID()
	there.IMAP.Host = "IMAP.Example.org"
	content := exportPart(t, oneAccount(t, there, "hunter2").accountsPart())

	if ds := here.accountsPart().Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
}

// An account's password moves bound to the servers the account names: the receiver gives it to
// those servers alone, a sender whose servers were changed behind its back exports none, and
// servers taken from a file take the device's password along.
func TestSetupTransferCarriesTheBinding(t *testing.T) {
	account := passwordAccount("pat@example.org")
	sender := oneAccount(t, account, "hunter2")
	here := newDevice(t)
	if r := importAll(here.accountsPart(), exportPart(t, sender.accountsPart())); len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	if v, ok, err := accounts.ReadSecret(here.secrets, accounts.PasswordKey(account.ID), account); err != nil || !ok || v.Reveal() != "hunter2" {
		t.Errorf("the account's servers: %v %v", ok, err)
	}
	elsewhere := account
	elsewhere.IMAP.Host = "imap.example.net"
	if _, ok, _ := accounts.ReadSecret(here.secrets, accounts.PasswordKey(account.ID), elsewhere); ok {
		t.Error("given to other servers")
	}

	// A copy of the sender's store with another host written in: its file carries no password.
	copied := newDevice(t)
	mustSave(t, copied.store, elsewhere)
	if err := accounts.KeepSecret(copied.secrets, accounts.PasswordKey(account.ID), account, model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	if v := secretOf(t, newDeviceWith(t, exportPart(t, copied.accountsPart())), accounts.PasswordKey(account.ID)); v != "" {
		t.Errorf("exported for other servers: %q", v)
	}

	// The owner takes the file's servers: the device's password goes along to them.
	moved := movedAccount(account)
	moved.ID = account.ID
	content := exportPart(t, oneAccount(t, moved, "other").accountsPart())
	if r := importAll(here.accountsPart(), content, "servers:pat@example.org"); len(r.Replaced) != 1 {
		t.Fatalf("report %+v", r)
	}
	now := accountsOf(t, here.store)[0]
	if v, ok, err := accounts.ReadSecret(here.secrets, accounts.PasswordKey(account.ID), now); err != nil || !ok || v.Reveal() != "hunter2" {
		t.Errorf("the servers taken: %v %v", ok, err)
	}
}

// newDeviceWith is a new device with the content imported.
func newDeviceWith(t *testing.T, content []byte) *fake.Secrets {
	t.Helper()
	d := newDevice(t)
	_ = importAll(d.accountsPart(), content)
	return d.secrets
}
