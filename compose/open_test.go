// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/services/push"
)

// The open build carries the owner's own server and the open providers (Gmail), and no Graph.
func TestTheOpenCompositionCarriesTheOwnServerAndGmail(t *testing.T) {
	accts := newAccounts(Open(fake.Services()), nil, &fake.Secrets{})
	if ids := accts.Providers.IDs(); !slices.Equal(ids, []model.ProviderID{model.Standard, gmail.ID}) {
		t.Errorf("providers %v", ids)
	}
	if bases := graphBases(accts.Providers); len(bases) != 0 {
		t.Errorf("Graph bases %v", bases)
	}
	if accts.Browser == nil {
		t.Error("the platform's browser is not given to the accounts")
	}
}

// The open build pushes through JMAP, the open method, on the accounts' passwords.
func TestTheOpenCompositionPushesThroughJMAP(t *testing.T) {
	o := Open(fake.Services())
	if o.PushMethods == nil {
		t.Fatal("no push methods")
	}
	methods := o.PushMethods(Pieces{Accounts: newAccounts(o, nil, &fake.Secrets{})})
	var kinds []string
	for _, m := range methods {
		kinds = append(kinds, m.Kind())
	}
	if !slices.Equal(kinds, []string{push.KindJMAP}) {
		t.Fatalf("push methods %v", kinds)
	}
}

// An outlook.com address is no different in the open build: the owner's own server's, its
// servers looked for in its SRV records; only its domain's mail exchangers are asked (whether
// its mail goes to Google), never the address.
func TestAnOutlookAddressIsDiscoveredAsAnyOwnServer(t *testing.T) {
	resolver := &fakes.DoH{}
	accts := newAccounts(Open(fake.Services()), nil, &fake.Secrets{})
	accts.DoH = resolver
	ctx := context.Background()
	if got := accts.ProviderFor(ctx, "jk@outlook.com"); got != model.Standard {
		t.Errorf("provider %q", got)
	}
	d, err := accounts.Discover(ctx, accts.DoH, "jk@outlook.com")
	if err != nil || d.IMAP.Host != "imap.outlook.com" || d.SMTP.Host != "smtp.outlook.com" || !d.Guessed {
		t.Errorf("discovered %+v, %v", d, err)
	}
	for _, name := range resolver.Asked() {
		if !strings.HasPrefix(name, "_") && name != "outlook.com" {
			t.Errorf("looked up %q", name)
		}
	}
}

// graphProvider is a composition's OAuth provider whose accounts keep calendars on Graph.
type graphProvider struct{ base string }

func (graphProvider) ID() model.ProviderID              { return "graph-test" }
func (graphProvider) Tokens() accounts.TokenSource      { return nil }
func (graphProvider) OAuth() oauth.Client               { return oauth.Client{ClientID: "test-client"} }
func (graphProvider) Scopes(accounts.Resource) []string { return nil }
func (p graphProvider) Servers() accounts.Servers       { return accounts.Servers{Graph: p.base} }

// A composition's providers join the own server, made on the daemon's secret store, and Graph
// sync is told where each has its Graph.
func TestAComposedProviderIsRegisteredWithItsGraph(t *testing.T) {
	secrets := &fake.Secrets{}
	var given platform.Secrets
	o := Options{Plan: "full", Platform: fake.Services(), Providers: func(s platform.Secrets) []accounts.Provider {
		given = s
		return []accounts.Provider{graphProvider{base: "https://graph.example.org/v1.0/"}}
	}}
	accts := newAccounts(o, nil, secrets)
	if ids := accts.Providers.IDs(); !slices.Equal(ids, []model.ProviderID{model.Standard, "graph-test", gmail.ID}) {
		t.Errorf("providers %v", ids)
	}
	if given != secrets {
		t.Error("the providers are not made on the daemon's secret store")
	}
	want := map[model.ProviderID]string{"graph-test": "https://graph.example.org/v1.0/"}
	if bases := graphBases(accts.Providers); !maps.Equal(bases, want) {
		t.Errorf("Graph bases %v", bases)
	}
}
