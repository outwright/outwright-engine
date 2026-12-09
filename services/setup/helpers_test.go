// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/oauth"
	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/store"
)

// quick is Argon2 at a cost a test seals in milliseconds.
var quick = adapter.Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 10}

const cloud model.ProviderID = "cloud"

// cloudProvider is an OAuth provider registered under a client id of its own; "" is none.
type cloudProvider struct{ clientID string }

func (cloudProvider) ID() model.ProviderID              { return cloud }
func (cloudProvider) Tokens() accounts.TokenSource      { return nil }
func (p cloudProvider) OAuth() oauth.Client             { return oauth.Client{ClientID: p.clientID} }
func (cloudProvider) Scopes(accounts.Resource) []string { return nil }
func (cloudProvider) Servers() accounts.Servers         { return accounts.Servers{} }
func providers(withCloud bool, clientID string) *accounts.Registry {
	r := accounts.NewRegistry(accounts.Standard{})
	if withCloud {
		r.Register(cloudProvider{clientID: clientID})
	}
	return r
}

func openStore(t testing.TB) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// setupAccount is an account on the owner's own server, signed in with a password, unless
// auth and provider say otherwise.
func setupAccount(email string, auth model.Auth, provider model.ProviderID) model.Account {
	a := model.NewAccount(model.NewAccountID(), email,
		model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.DisplayName = "Owner"
	a.ColorIndex = 2
	a.Signature = "-- \nOwner"
	a.SortOrder = 1
	a.CalDAV = "https://dav.example.org/"
	a.Auth = auth
	a.Provider = provider
	return a
}

func passwordAccount(email string) model.Account {
	return setupAccount(email, model.AuthPassword, model.Standard)
}

func mustSave(t testing.TB, s AccountStore, a model.Account) {
	t.Helper()
	if err := s.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func mustSet(t testing.TB, s interface {
	Set(string, model.Secret) error
}, key, value string) {
	t.Helper()
	if err := s.Set(key, model.NewSecret(value)); err != nil {
		t.Fatal(err)
	}
}

// secretOf is the value under key, "" for none: an account's password or refresh token as kept,
// whatever servers it is bound to (TestSetupTransferCarriesTheBinding tests the binding).
func secretOf(t testing.TB, s *fake.Secrets, key string) string {
	t.Helper()
	v, _, err := s.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var bound struct {
		Secret string `json:"secret"`
	}
	if strings.HasPrefix(v.Reveal(), "{") && json.Unmarshal([]byte(v.Reveal()), &bound) == nil && bound.Secret != "" {
		return bound.Secret
	}
	return v.Reveal()
}

func accountsOf(t testing.TB, s AccountStore) []model.Account {
	t.Helper()
	all, err := s.Accounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func emails(all []model.Account) []string {
	out := []string{}
	for _, a := range all {
		out = append(out, a.Email)
	}
	return out
}

func accountItem(label string) Item { return Item{Kind: ItemAccount, Label: label} }

func calendarItem(label string) Item { return Item{Kind: ItemCalendar, Label: label} }

// refusingSecrets refuses to keep anything under one key, as a secret store that fails would.
type refusingSecrets struct {
	*fake.Secrets
	refused string
}

func (r refusingSecrets) Set(key string, v model.Secret) error {
	if key == r.refused {
		return errors.New("refused")
	}
	return r.Secrets.Set(key, v)
}

// keepingStore cannot remove an account.
type keepingStore struct{ *store.Store }

func (keepingStore) RemoveAccount(context.Context, model.AccountID) error {
	return errors.New("kept")
}

// switches is the Notifications switch per account in memory; err fails every set.
type switches struct {
	mu  sync.Mutex
	on  map[model.AccountID]bool
	err error
}

func (s *switches) Notifies(_ context.Context, id model.AccountID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[id], nil
}

func (s *switches) SetNotifies(_ context.Context, id model.AccountID, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if s.on == nil {
		s.on = map[model.AccountID]bool{}
	}
	s.on[id] = on
	return nil
}

// device is one device's store and secret store, with the open parts over them.
type device struct {
	store         *store.Store
	secrets       *fake.Secrets
	notifications *switches
}

func newDevice(t testing.TB) *device {
	return &device{store: openStore(t), secrets: &fake.Secrets{}, notifications: &switches{}}
}

func (d *device) accountsPart() *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: d.store, Secrets: d.secrets, Providers: providers(true, "client-a"),
		Notifications: d.notifications})
}

func (d *device) parts(extra ...Part) *Registry {
	r := &Registry{}
	r.Register(NewSubscriptionsPart(SubscriptionsConfig{Store: d.store, Secrets: d.secrets}))
	r.Register(d.accountsPart())
	for _, p := range extra {
		r.Register(p)
	}
	return r
}

func (d *device) exchange(extra ...Part) *Exchange {
	return &Exchange{Parts: d.parts(extra...), Device: "Test phone", Parameters: quick, Secrets: d.secrets}
}

const holidaysAddress = "https://cal.example.org/s3cret/holidays.ics"

// sender is a device with one password account and one subscribed calendar.
func sender(t testing.TB) *device {
	t.Helper()
	d := newDevice(t)
	a := passwordAccount("pat@example.org")
	mustSave(t, d.store, a)
	mustSet(t, d.secrets, accounts.PasswordKey(a.ID), "hunter2")
	addSubscription(t, d, "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33", "Holidays", 0x2E9E6B, holidaysAddress)
	return d
}

func addSubscription(t testing.TB, d *device, key, name string, color int, address string) {
	t.Helper()
	if _, err := d.store.AddSubscription(context.Background(), key, "cal.example.org", name, &color); err != nil {
		t.Fatal(err)
	}
	if address != "" {
		mustSet(t, d.secrets, calendar.SubscriptionKey(key), address)
	}
}

func subscriptionsOf(t testing.TB, d *device) []model.CalendarSubscription {
	t.Helper()
	all, err := d.store.Subscriptions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func exportBundle(t testing.TB, e *Exchange) adapter.Bundle {
	t.Helper()
	b, _, err := e.ExportBundle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ids(ds []Difference) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

func containsSkip(r Report, s Skip) bool { return slices.Contains(r.Skipped, s) }
