// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// testSecrets is the keychain under a service of this test's own, emptied at cleanup; the test
// skips when this session has no keychain to reach, as on a runner without a login session.
func testSecrets(t *testing.T, keys ...string) platform.Secrets { return testSecretsIn(t, t, keys...) }

// testSecretsIn is testSecrets with its cleanup on t and its skip on step, so a scenario's one step
// that needs the keychain skips alone when there is none.
func testSecretsIn(t, step *testing.T, keys ...string) platform.Secrets {
	t.Helper()
	var b [8]byte
	_, _ = rand.Read(b[:])
	s := Secrets(fmt.Sprintf("app.outwright.daemon.test-%x", b))
	t.Cleanup(func() {
		for _, k := range keys {
			_ = s.Remove(k)
		}
	})
	if _, _, err := s.Get(keys[0]); err != nil {
		skipWithoutKeychain(step, err)
		step.Fatal(err)
	}
	if err := s.Set(keys[0], model.NewSecret("probe")); err != nil {
		skipWithoutKeychain(step, err)
		step.Fatal(err)
	}
	return s
}

func skipWithoutKeychain(t *testing.T, err error) {
	t.Helper()
	var ke *KeychainError
	if errors.As(err, &ke) && ke.Unreachable() {
		t.Skipf("the keychain cannot be reached in this session: %v", err)
	}
}

// fakeStore is a keychain in memory.
type fakeStore struct {
	items map[string]string
	fail  error
}

func newFake(items map[string]string) *fakeStore {
	if items == nil {
		items = map[string]string{}
	}
	return &fakeStore{items: items}
}

func (f *fakeStore) Get(key string) (model.Secret, bool, error) {
	if f.fail != nil {
		return model.Secret{}, false, f.fail
	}
	v, ok := f.items[key]
	return model.NewSecret(v), ok, nil
}

func (f *fakeStore) Set(key string, v model.Secret) error {
	if f.fail != nil {
		return f.fail
	}
	f.items[key] = v.Reveal()
	return nil
}

func (f *fakeStore) Remove(key string) error {
	if f.fail != nil {
		return f.fail
	}
	delete(f.items, key)
	return nil
}

type failingSet struct{ *fakeStore }

func (f *failingSet) Set(string, model.Secret) error { return errors.New("no room") }

func (f *fakeStore) Add(key string, v model.Secret) error {
	if f.fail != nil {
		return f.fail
	}
	if _, ok := f.items[key]; ok {
		return platform.ErrSecretExists
	}
	f.items[key] = v.Reveal()
	return nil
}

func (f *fakeStore) List() ([]string, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return slices.Collect(maps.Keys(f.items)), nil
}

func (f *fakeStore) RemoveAll() error {
	if f.fail != nil {
		return f.fail
	}
	clear(f.items)
	return nil
}

// TestTheMacKeychainAndMigration is the Keychain as the daemon uses it, under a service of the
// test's own, and the move of secrets from the login keychain to the access group, over in-memory
// keychains.
func TestTheMacKeychainAndMigration(t *testing.T) {
	var s platform.Secrets // nil when this session has no keychain; the steps that need it skip
	var b [8]byte
	_, _ = rand.Read(b[:])
	other := Secrets(fmt.Sprintf("app.outwright.daemon.test-other-%x", b))
	outer := t
	t.Cleanup(func() { _ = other.Remove("password/a1") })

	if !t.Run("the keychain keeps a secret, reads it back, forgets it, and refuses a key it cannot hold", func(t *testing.T) {
		s = testSecretsIn(outer, t, "probe", "password/a1", "refresh/a2", "push/x")
		if _, ok, err := s.Get("password/nobody"); ok || err != nil {
			t.Fatalf("an absent secret: %v %v", ok, err)
		}
		if err := s.Set("password/a1", model.NewSecret("hunter2 ✓")); err != nil {
			t.Fatal(err)
		}
		if v, ok, err := s.Get("password/a1"); err != nil || !ok || v.Reveal() != "hunter2 ✓" {
			t.Fatalf("read back %v %v", ok, err)
		}
		if _, ok, err := other.Get("password/a1"); ok || err != nil {
			t.Fatalf("another service read it: %v %v", ok, err)
		}
		for _, k := range []string{"", "a\x00b"} {
			if err := s.Set(k, model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
				t.Fatalf("%q: got %v", k, err)
			}
		}
		if err := s.Remove("password/a1"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.Get("password/a1"); ok || err != nil {
			t.Fatalf("a removed secret: %v %v", ok, err)
		}
		if err := s.Remove("password/a1"); err != nil {
			t.Fatalf("removing an absent secret: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a session without a keychain is unreachable, and the access group follows the entitlement", func(t *testing.T) {
		for _, status := range []int32{-25308, -25294, -25293} {
			if !(&KeychainError{Op: "get", Status: status}).Unreachable() {
				t.Errorf("%d is reachable", status)
			}
		}
		if (&KeychainError{Op: "get", Status: -25299}).Unreachable() {
			t.Error("a duplicate item is unreachable")
		}
		for _, c := range []struct {
			entitled []string
			group    string
		}{
			{nil, ""},
			{[]string{""}, ""},
			{[]string{"TEAM.app.outwright.daemon"}, "TEAM.app.outwright.daemon"},
			{[]string{"TEAM.app.outwright.daemon", "TEAM.other"}, "TEAM.app.outwright.daemon"},
			{[]string{"", "TEAM.app.outwright.daemon"}, "TEAM.app.outwright.daemon"},
			{[]string{"a\x00b"}, ""},
		} {
			if got := keychainGroup(c.entitled); got != c.group {
				t.Errorf("%q: got %q, want %q", c.entitled, got, c.group)
			}
		}
		// This test binary is unsigned: it carries no access group, its secrets are in the login keychain.
		if groups := entitledKeychainGroups(); len(groups) != 0 {
			t.Fatalf("an unsigned test binary is entitled to %q", groups)
		}
		if k, ok := Secrets("app.outwright.daemon.test").(keychain); !ok || k.group != "" {
			t.Fatalf("got %#v", Secrets("app.outwright.daemon.test"))
		}
		if g, ok := KeychainGroup(); ok || g != "" {
			t.Fatalf("an unsigned test binary has the group %q", g)
		}
	}) {
		return
	}

	if !t.Run("another home's secrets are under a service of its own, and remove all empties one service only", func(t *testing.T) {
		if s == nil {
			t.Skip("no keychain in this session")
		}
		keys := []string{"password/a1", "refresh/a2", "push/x"}
		for _, k := range keys {
			if err := s.Set(k, model.NewSecret("v-"+k)); err != nil {
				t.Fatal(err)
			}
		}
		if err := other.Set("password/zz", model.NewSecret("elsewhere")); err != nil {
			t.Fatal(err)
		}
		listed, err := s.(platform.SecretLister).List()
		slices.Sort(listed)
		if want := []string{"password/a1", "probe", "push/x", "refresh/a2"}; err != nil || !slices.Equal(listed, want) {
			t.Fatalf("listed %q %v, want %q", listed, err, want)
		}
		_ = other.Remove("password/zz")
		adder, ok := s.(platform.SecretAdder)
		if !ok {
			t.Fatal("the keychain cannot add")
		}
		if err := adder.Add("refresh/a2", model.NewSecret("second")); !errors.Is(err, platform.ErrSecretExists) {
			t.Fatalf("adding over a kept secret: %v", err)
		}
		if v, _, _ := s.Get("refresh/a2"); v.Reveal() != "v-refresh/a2" {
			t.Fatalf("an add replaced the kept secret with %q", v.Reveal())
		}
		for _, store := range []platform.Secrets{s, migrating{group: s, login: s}} {
			homes, ok := store.(platform.HomeSecrets)
			if !ok {
				t.Fatalf("%T keeps no home apart", store)
			}
			if v, ok, err := homes.ForHome("").Get("password/a1"); err != nil || !ok || v.Reveal() != "v-password/a1" {
				t.Fatalf("%T: the owner's home reads %v %v", store, ok, err)
			}
			apart := homes.ForHome("0123456789abcdef")
			if _, ok, err := apart.Get("password/a1"); ok || err != nil {
				t.Fatalf("%T: another home read the owner's: %v %v", store, ok, err)
			}
			if err := apart.Set("password/a1", model.NewSecret("other")); err != nil {
				t.Fatal(err)
			}
			if v, _, _ := s.Get("password/a1"); v.Reveal() != "v-password/a1" {
				t.Fatalf("%T: another home wrote over the owner's", store)
			}
			_ = apart.Remove("password/a1")
		}

		if err := other.Set("password/a1", model.NewSecret("kept")); err != nil {
			t.Fatal(err)
		}
		forget, ok := s.(platform.SecretsForgetter)
		if !ok {
			t.Fatal("the keychain cannot remove all its secrets")
		}
		if err := forget.RemoveAll(); err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if _, ok, err := s.Get(k); ok || err != nil {
				t.Errorf("%s left: %v %v", k, ok, err)
			}
		}
		if v, ok, err := other.Get("password/a1"); !ok || err != nil || v.Reveal() != "kept" {
			t.Errorf("another service's secret went: %v %v", ok, err)
		}
		if err := forget.RemoveAll(); err != nil {
			t.Errorf("removing all of nothing: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a secret the login keychain kept moves into the group, and the group's own wins", func(t *testing.T) {
		group := newFake(nil)
		login := newFake(map[string]string{"password/a1": "hunter2"})
		m := migrating{group: group, login: login}
		if v, ok, err := m.Get("password/a1"); err != nil || !ok || v.Reveal() != "hunter2" {
			t.Fatalf("got %v %v", ok, err)
		}
		if group.items["password/a1"] != "hunter2" {
			t.Fatal("the secret was not moved into the group")
		}
		if _, left := login.items["password/a1"]; left {
			t.Fatal("the login keychain still holds the secret")
		}

		group = newFake(map[string]string{"k": "new"})
		login = newFake(map[string]string{"k": "old"})
		if v, ok, err := (migrating{group: group, login: login}).Get("k"); err != nil || !ok || v.Reveal() != "new" {
			t.Fatalf("a stale login item beat the group's: %q %v %v", v.Reveal(), ok, err)
		}
		if login.items["k"] != "old" {
			t.Fatal("the stale item was touched")
		}

		if _, ok, err := (migrating{group: newFake(nil), login: newFake(nil)}).Get("k"); ok || err != nil {
			t.Fatalf("absent in both: %v %v", ok, err)
		}

		both, err := (migrating{group: newFake(map[string]string{"a": "1", "b": "2"}), login: newFake(map[string]string{"b": "old", "c": "3"})}).List()
		slices.Sort(both)
		if want := []string{"a", "b", "c"}; err != nil || !slices.Equal(both, want) {
			t.Fatalf("listed %q %v, want %q", both, err, want)
		}

		unreachable := newFake(nil)
		unreachable.fail = &KeychainError{Op: "list", Status: errSecInteractionNotAllowed}
		if keys, err := (migrating{group: newFake(map[string]string{"a": "1"}), login: unreachable}).List(); err != nil || !slices.Equal(keys, []string{"a"}) {
			t.Fatalf("with the login keychain out of reach: %q %v", keys, err)
		}

		group, login = newFake(nil), newFake(map[string]string{"old": "v"})
		adding := migrating{group: group, login: login}
		if err := adding.Add("old", model.NewSecret("new")); !errors.Is(err, platform.ErrSecretExists) {
			t.Fatalf("adding over a login keychain's secret: %v", err)
		}
		if err := adding.Add("k", model.NewSecret("v")); err != nil || group.items["k"] != "v" {
			t.Fatalf("add: %v %v", err, group.items)
		}
		if err := adding.Add("k", model.NewSecret("w")); !errors.Is(err, platform.ErrSecretExists) || group.items["k"] != "v" {
			t.Fatalf("a second add: %v %v", err, group.items)
		}

		failing := newFake(nil)
		taker := newFake(map[string]string{"k": "v"})
		if v, ok, err := (migrating{group: &failingSet{failing}, login: taker}).Get("k"); err != nil || !ok || v.Reveal() != "v" || taker.items["k"] != "v" {
			t.Fatalf("a group that cannot take the secret: %v %v, login %v", ok, err, taker.items)
		}
	}) {
		return
	}

	if !t.Run("a login keychain that cannot be reached or is declined is a miss, and one that fails is an error", func(t *testing.T) {
		for _, miss := range []error{
			&KeychainError{Op: "get", Status: errSecInteractionNotAllowed},
			&KeychainError{Op: "get", Status: errSecUserCanceled},
		} {
			login := newFake(nil)
			login.fail = miss
			if _, ok, err := (migrating{group: newFake(nil), login: login}).Get("k"); ok || err != nil {
				t.Errorf("%v: got %v %v", miss, ok, err)
			}
		}
		for _, fail := range []error{&KeychainError{Op: "get", Status: -50}, errors.New("unreadable item")} {
			login := newFake(nil)
			login.fail = fail
			if _, ok, err := (migrating{group: newFake(nil), login: login}).Get("k"); ok || err == nil {
				t.Errorf("%v: a failed read was taken for a miss: %v %v", fail, ok, err)
			}
		}
	}) {
		return
	}

	t.Run("migrating writes act on the group and removals reach the login keychain too", func(t *testing.T) {
		group := newFake(map[string]string{"k": "new"})
		login := newFake(map[string]string{"k": "old"})
		m := migrating{group: group, login: login}
		if err := m.Remove("k"); err != nil {
			t.Fatal(err)
		}
		if len(group.items)+len(login.items) != 0 {
			t.Fatalf("left %v %v", group.items, login.items)
		}
		if err := m.Set("k", model.NewSecret("v")); err != nil || group.items["k"] != "v" || len(login.items) != 0 {
			t.Fatalf("set: %v %v %v", err, group.items, login.items)
		}
		login.items["z"] = "old"
		if err := m.RemoveAll(); err != nil {
			t.Fatal(err)
		}
		if len(group.items) != 0 || len(login.items) != 0 {
			t.Fatalf("left: group %v, login %v", group.items, login.items)
		}
	})
}
