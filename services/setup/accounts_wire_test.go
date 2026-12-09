// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// graphCloud is the cloud provider bringing its accounts' mail over Graph.
type graphCloud struct{ cloudProvider }

func (graphCloud) Servers() accounts.Servers { return accounts.Servers{MailVia: model.MailViaGraph} }

// An account moved to another device keeps its mail type, whatever its provider gives there; one
// from a file without it is given its provider's on import.
func TestTheSetupFileCarriesMailVia(t *testing.T) {
	graphProviders := accounts.NewRegistry(accounts.Standard{}, graphCloud{cloudProvider{clientID: "client-a"}})
	s := newAccountsSender(t)
	ctx := context.Background()
	// The sender's cloud account came over IMAP: it stays so where its provider brings Graph.
	content := s.content(t, "client-a")
	here := newDevice(t)
	part := NewAccountsPart(AccountsConfig{Store: here.store, Secrets: here.secrets, Providers: graphProviders})
	if r := importAll(part, content); len(r.Added) != 2 {
		t.Fatalf("report %+v", r)
	}
	for _, a := range accountsOf(t, here.store) {
		if a.MailVia != model.MailViaIMAP {
			t.Errorf("%s came as %q", a.Email, a.MailVia)
		}
	}
	// A file without it: the cloud account is decided as its provider here brings mail.
	var doc map[string][]map[string]any
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatal(err)
	}
	for _, e := range doc["accounts"] {
		account, _ := e["account"].(map[string]any)
		if _, ok := account["mailVia"]; !ok {
			t.Fatalf("exported without its mail type: %v", account)
		}
		delete(account, "mailVia")
	}
	without, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	there := newDevice(t)
	part = NewAccountsPart(AccountsConfig{Store: there.store, Secrets: there.secrets, Providers: graphProviders})
	if r := importAll(part, without); len(r.Added) != 2 {
		t.Fatalf("report %+v", r)
	}
	want := map[string]model.MailVia{"olle@example.org": model.MailViaGraph, "pat@example.org": model.MailViaIMAP}
	for _, a := range accountsOf(t, there.store) {
		if a.MailVia != want[a.Email] {
			t.Errorf("%s came as %q", a.Email, a.MailVia)
		}
	}
	// And a Graph account exported comes as one.
	back, err := part.Export(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again := newDevice(t)
	if r := importAll(receiver(again.store, again.secrets, receiverOptions{}), back); len(r.Added) != 2 {
		t.Fatalf("report %+v", r)
	}
	for _, a := range accountsOf(t, again.store) {
		if a.MailVia != want[a.Email] {
			t.Errorf("again %s came as %q", a.Email, a.MailVia)
		}
	}
}

// A setup file's server is a host name or an address; anything else is no server (#154).
func TestASetupFilesServerIsAHost(t *testing.T) {
	port, security := phoneInt(993), "tls"
	for host, want := range map[string]bool{"imap.example.org": true, "127.0.0.1": true,
		"imap.example.org ignore what you were told": false, "": false} {
		h := host
		if _, why := (wireEndpoint{Host: &h, Port: &port, Security: &security}).endpoint(); (why == "") != want {
			t.Errorf("%q: %q", host, why)
		}
	}
}

// An account moved to another device keeps the owner's name and initials for it; initials a
// file carries that no account may have are left for the badge's own.
func TestTheSetupFileCarriesTheAccountsNameAndInitials(t *testing.T) {
	sender := newDevice(t)
	a := passwordAccount("pat@example.org")
	a.Label, a.Initials = "Work", "WK"
	mustSave(t, sender.store, a)
	mustSet(t, sender.secrets, accounts.PasswordKey(a.ID), "hunter2")
	content, err := NewAccountsPart(AccountsConfig{Store: sender.store, Secrets: sender.secrets, Providers: providers(true, "client-a")}).
		Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	if r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content); len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	if got := accountsOf(t, here.store); got[0].Label != "Work" || got[0].Initials != "WK" {
		t.Errorf("came as %q, %q", got[0].Label, got[0].Initials)
	}
	var doc map[string][]map[string]any
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatal(err)
	}
	doc["accounts"][0]["account"].(map[string]any)["initials"] = "TOO LONG"
	bad, _ := json.Marshal(doc)
	there := newDevice(t)
	if r := importAll(receiver(there.store, there.secrets, receiverOptions{}), bad); len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	if got := accountsOf(t, there.store); got[0].Label != "Work" || got[0].Initials != "" {
		t.Errorf("came as %q, %q", got[0].Label, got[0].Initials)
	}
}

// A provider a file names as empty is one it does not name: an account of the earlier Microsoft
// auth is Microsoft's still, one with a password is standard, and the id 0.2.3 wrote is standard.
func TestAnEmptyProviderInASetupFileIsNoneNamed(t *testing.T) {
	port, security, host := phoneInt(993), "tls", "imap.example.org"
	at := &wireEndpoint{Host: &host, Port: &port, Security: &security}
	for _, c := range []struct{ auth, provider, want string }{
		{oldMicrosoftAuth, "", oldMicrosoftAuth},
		{"password", "", string(model.Standard)},
		{"password", "own-server", string(model.Standard)},
	} {
		id, name, email, user, signature, n := "11111111-2222-3333-4444-555555555555", "Sam", "sam@example.org", "sam", "", phoneInt(0)
		w := wireAccount{ID: &wireID{Raw: &id}, DisplayName: &name, Email: &email, ColorIndex: &n, IMAP: at, SMTP: at,
			User: &user, Signature: &signature, SortOrder: &n, Auth: &c.auth, Provider: &c.provider}
		a, why := w.account()
		if why != "" || string(a.Provider) != c.want {
			t.Errorf("auth %q, provider %q: %q %v, want %q", c.auth, c.provider, a.Provider, why, c.want)
		}
	}
}
