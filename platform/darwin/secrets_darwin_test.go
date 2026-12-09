// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// testSecrets is the keychain under a service of this test's own, emptied at cleanup; the test
// skips when this session has no keychain to reach, as on a runner without a login session.
func testSecrets(t *testing.T, keys ...string) platform.Secrets {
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
		skipWithoutKeychain(t, err)
		t.Fatal(err)
	}
	if err := s.Set(keys[0], model.NewSecret("probe")); err != nil {
		skipWithoutKeychain(t, err)
		t.Fatal(err)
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

func TestAKeychainSecretReadsBack(t *testing.T) {
	s := testSecrets(t, "password/a1")
	if err := s.Set("password/a1", model.NewSecret("hunter2 ✓")); err != nil {
		t.Fatal(err)
	}
	v, ok, err := s.Get("password/a1")
	if err != nil || !ok || v.Reveal() != "hunter2 ✓" {
		t.Fatalf("got %v %v", ok, err)
	}
}

func TestARemovedKeychainSecretIsGone(t *testing.T) {
	s := testSecrets(t, "password/a1")
	if err := s.Remove("password/a1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get("password/a1"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
	if err := s.Remove("password/a1"); err != nil {
		t.Fatalf("removing an absent secret: %v", err)
	}
}

func TestAnAbsentKeychainSecretIsNotAnError(t *testing.T) {
	s := testSecrets(t, "probe", "password/nobody")
	if _, ok, err := s.Get("password/nobody"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

func TestKeychainSecretsAreKeptApartByService(t *testing.T) {
	s := testSecrets(t, "password/a1")
	if err := s.Set("password/a1", model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	other := Secrets("app.outwright.daemon.test-other-" + strings.Repeat("0", 4))
	if _, ok, err := other.Get("password/a1"); ok || err != nil {
		t.Fatalf("another service read it: %v %v", ok, err)
	}
}

func TestAKeyTheKeychainCannotHoldIsRefused(t *testing.T) {
	s := Secrets("app.outwright.daemon.test")
	for _, k := range []string{"", "a\x00b"} {
		if err := s.Set(k, model.NewSecret("x")); !errors.Is(err, platform.ErrSecretKey) {
			t.Errorf("%q: got %v", k, err)
		}
	}
}

func TestAKeychainWithoutASessionIsUnreachable(t *testing.T) {
	for _, status := range []int32{-25308, -25294, -25293} {
		if !(&KeychainError{Op: "get", Status: status}).Unreachable() {
			t.Errorf("%d is reachable", status)
		}
	}
	if (&KeychainError{Op: "get", Status: -25299}).Unreachable() {
		t.Error("a duplicate item is unreachable")
	}
}

func TestTheKeychainIsChosenByTheAccessGroupEntitlement(t *testing.T) {
	for _, c := range []struct {
		entitled []string
		group    string
	}{
		{nil, ""},
		{[]string{}, ""},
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
}

// An unsigned binary, as this test's, carries no access group: its secrets are in the login keychain.
func TestWithoutTheEntitlementTheLoginKeychainIsUsed(t *testing.T) {
	if groups := entitledKeychainGroups(); len(groups) != 0 {
		t.Fatalf("an unsigned test binary is entitled to %q", groups)
	}
	if k, ok := Secrets("app.outwright.daemon.test").(keychain); !ok || k.group != "" {
		t.Fatalf("got %#v", Secrets("app.outwright.daemon.test"))
	}
}

func TestRemoveAllEmptiesTheKeychainServiceOnly(t *testing.T) {
	keys := []string{"password/a1", "refresh/a2", "push/x"}
	s := testSecrets(t, keys...)
	for _, k := range keys {
		if err := s.Set(k, model.NewSecret("v-"+k)); err != nil {
			t.Fatal(err)
		}
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	other := Secrets(fmt.Sprintf("app.outwright.daemon.test-other-%x", b))
	t.Cleanup(func() { _ = other.Remove("password/a1") })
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
}

// Another home's secrets are under a service of its own: it reads none of the owner's, and the
// owner's are left as they are, also through the move from the login keychain.
func TestAHomesSecretsAreItsOwn(t *testing.T) {
	s := testSecrets(t, "password/a1")
	if err := s.Set("password/a1", model.NewSecret("hunter2")); err != nil {
		t.Fatal(err)
	}
	base, ok := s.(keychain)
	if !ok {
		t.Fatalf("got %#v", s)
	}
	for _, store := range []platform.Secrets{base, migrating{group: base, login: base}} {
		homes, ok := store.(platform.HomeSecrets)
		if !ok {
			t.Fatalf("%T keeps no home apart", store)
		}
		if homes.ForHome("") == nil {
			t.Fatal("no store for the owner's home")
		}
		if v, ok, err := homes.ForHome("").Get("password/a1"); err != nil || !ok || v.Reveal() != "hunter2" {
			t.Errorf("%T: the owner's home reads %v %v", store, ok, err)
		}
		other := homes.ForHome("0123456789abcdef")
		t.Cleanup(func() { _ = other.Remove("password/a1") })
		if _, ok, err := other.Get("password/a1"); ok || err != nil {
			t.Errorf("%T: another home read the owner's: %v %v", store, ok, err)
		}
		if err := other.Set("password/a1", model.NewSecret("other")); err != nil {
			t.Fatal(err)
		}
		if v, _, _ := s.Get("password/a1"); v.Reveal() != "hunter2" {
			t.Errorf("%T: another home wrote over the owner's", store)
		}
		_ = other.Remove("password/a1")
	}
}
