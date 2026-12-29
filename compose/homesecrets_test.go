// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/push"
	"github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/store"
)

// homeSecrets is a secret store that keeps each home's secrets apart, as the Mac's keychain does
// under a service per home.
type homeSecrets struct {
	*fake.Secrets
	mu    sync.Mutex
	homes map[string]*fake.Secrets
}

func (h *homeSecrets) ForHome(identity string) platform.Secrets {
	h.mu.Lock()
	defer h.mu.Unlock()
	if identity == "" {
		return h.Secrets
	}
	if h.homes == nil {
		h.homes = map[string]*fake.Secrets{}
	}
	s, ok := h.homes[identity]
	if !ok {
		s = &fake.Secrets{}
		h.homes[identity] = s
	}
	return s
}

// secretsOf is the secret store the engine of home opens with.
func secretsOf(t *testing.T, store *homeSecrets, home string) platform.Secrets {
	t.Helper()
	var given platform.Secrets
	services := fake.Services()
	services.Secrets = store
	o := compose.Options{Plan: "open", Platform: services,
		Protections: func(_ string, s platform.Secrets) ([]mail.Protection, compose.Stores, error) {
			given = s
			return nil, compose.Stores{}, nil
		}}
	e, err := compose.OpenOnce(context.Background(), o, home)
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	return given
}

// countingSecrets counts the reads of the store it wraps.
type countingSecrets struct {
	*homeSecrets
	mu    sync.Mutex
	reads int
}

func (c *countingSecrets) Get(key string) (model.Secret, bool, error) {
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	return c.homeSecrets.Get(key)
}

func (c *countingSecrets) read() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// openHome opens the engine of home on store once, its composition naming the secrets of its own
// stores (own, shared), and is the home's secret store it opened with.
func openHome(t *testing.T, secrets platform.Secrets, home string, own, shared []string) platform.Secrets {
	t.Helper()
	var given platform.Secrets
	services := fake.Services()
	services.Secrets = secrets
	o := compose.Options{Plan: "open", Platform: services,
		Protections: func(_ string, s platform.Secrets) ([]mail.Protection, compose.Stores, error) {
			given = s
			return nil, compose.Stores{Secrets: func(context.Context) (compose.SecretNames, error) {
				return compose.SecretNames{Own: own, Shared: shared}, nil
			}}, nil
		}}
	e, err := compose.OpenOnce(context.Background(), o, home)
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	return given
}

// Each home keeps its secrets in a service of its own: the owner's home reads the store as ever,
// another home reads its own, a home older than that moves what is its alone once, and a new home
// never reads the shared service.
func TestEachHomeKeepsItsOwnSecrets(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	if !t.Run("another home reads a service of its own, also named by another path", func(t *testing.T) {
		owners, err := protocol.OwnersHome()
		if err != nil {
			t.Fatal(err)
		}
		store := &homeSecrets{Secrets: &fake.Secrets{}}
		if err := store.Set("password/a", model.NewSecret("hunter2")); err != nil {
			t.Fatal(err)
		}

		// The owner's own home reads the store as it always has.
		if s := secretsOf(t, store, owners); s == nil {
			t.Fatal("no secrets given")
		} else if v, ok, _ := s.Get("password/a"); !ok || v.Reveal() != "hunter2" {
			t.Error("the owner's home does not read its secrets")
		}

		// Another home reads a store of its own: none of the owner's, and its own again next time,
		// also when named by another path to the same folder.
		other := filepath.Join(t.TempDir(), "other")
		s := secretsOf(t, store, other)
		if _, ok, _ := s.Get("password/a"); ok {
			t.Error("another home reads the owner's secrets")
		}
		if err := s.Set("password/b", model.NewSecret("other")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(other, link); err != nil {
			t.Fatal(err)
		}
		for _, home := range []string{other, link} {
			if v, ok, _ := secretsOf(t, store, home).Get("password/b"); !ok || v.Reveal() != "other" {
				t.Errorf("%s does not read its own secrets", home)
			}
		}
		if _, ok, _ := store.Get("password/b"); ok {
			t.Error("another home wrote to the owner's secrets")
		}
	}) {
		return
	}
	if !t.Run("an older home moves its own secrets once and takes none of another's", func(t *testing.T) {
		ctx := context.Background()
		home := filepath.Join(t.TempDir(), "older")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(filepath.Join(home, "outwright.db"))
		if err != nil {
			t.Fatal(err)
		}
		a := model.NewAccount(model.NewAccountID(), "jk@example.org",
			model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}, model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := st.AddSubscription(ctx, "feed1", "calendar.example.org", "Feed", nil); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePushRegistration(ctx, store.PushRegistration{Subscription: "sub1", PushURL: "https://relay.example.org/p", Account: a, Method: "jmap", Handle: "h1"}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetPushDevice(ctx, store.PushDevice{ID: "device1", Token: []byte{1}}); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		// What the home kept before its secrets had a service of their own, beside another home's.
		shared := &homeSecrets{Secrets: &fake.Secrets{}}
		held := map[string]string{
			accounts.PasswordKey(a.ID):        "hunter2",
			accounts.RefreshKey(a.ID):         "refresh",
			calendar.SubscriptionKey("feed1"): "https://calendar.example.org/feed.ics",
			push.SecretKey("sub1"):            "keys",
			push.DeviceKey:                    "device secret",
			setup.MemoryKey:                   "{}",
			"closed/own":                      "own key",
			"closed/shared":                   "store key",
			accounts.PasswordKey("someone"):   "theirs",
			"closed/theirs":                   "their key",
			calendar.SubscriptionKey("feed2"): "https://calendar.example.org/theirs.ics",
		}
		for k, v := range held {
			if err := shared.Set(k, model.NewSecret(v)); err != nil {
				t.Fatal(err)
			}
		}
		own := []string{"closed/own", "closed/theirs-not-held"}
		s := openHome(t, shared, home, own, []string{"closed/shared"})

		moved := []string{accounts.PasswordKey(a.ID), accounts.RefreshKey(a.ID), calendar.SubscriptionKey("feed1"), push.SecretKey("sub1"), "closed/own"}
		copied := []string{push.DeviceKey, setup.MemoryKey, "closed/shared"}
		for _, k := range append(append([]string{}, moved...), copied...) {
			if v, ok, _ := s.Get(k); !ok || v.Reveal() != held[k] {
				t.Errorf("the home does not hold %s", k)
			}
		}
		for _, k := range moved {
			if _, ok, _ := shared.Get(k); ok {
				t.Errorf("%s, the home's alone, is still in the shared service", k)
			}
		}
		for _, k := range append(copied, accounts.PasswordKey("someone"), "closed/theirs", calendar.SubscriptionKey("feed2")) {
			if _, ok, _ := shared.Get(k); !ok {
				t.Errorf("%s left the shared service", k)
			}
		}
		for _, k := range []string{accounts.PasswordKey("someone"), "closed/theirs", calendar.SubscriptionKey("feed2")} {
			if _, ok, _ := s.Get(k); ok {
				t.Errorf("the home took %s, which it does not hold", k)
			}
		}

		// Once: what is in the shared service later is never moved again.
		if err := shared.Set(accounts.PasswordKey(a.ID), model.NewSecret("later")); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(accounts.PasswordKey(a.ID)); err != nil {
			t.Fatal(err)
		}
		again := openHome(t, shared, home, own, []string{"closed/shared"})
		if _, ok, _ := again.Get(accounts.PasswordKey(a.ID)); ok {
			t.Error("the secrets were moved a second time")
		}
	}) {
		return
	}
	t.Run("a new home never reads the shared service", func(t *testing.T) {
		shared := &countingSecrets{homeSecrets: &homeSecrets{Secrets: &fake.Secrets{}}}
		if err := shared.Set("closed/shared", model.NewSecret("store key")); err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(t.TempDir(), "new")
		for range 2 {
			s := openHome(t, shared, home, []string{"closed/own"}, []string{"closed/shared"})
			if _, ok, _ := s.Get("closed/shared"); ok {
				t.Error("a new home took the shared service's secret")
			}
		}
		if n := shared.read(); n != 0 {
			t.Errorf("a new home read the shared service %d times", n)
		}
	})
}
