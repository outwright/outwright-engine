// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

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

// A secret a login-keychain release kept is read after the upgrade to the access group, moved
// into the group and taken out of the login keychain.
func TestASecretInTheLoginKeychainMovesIntoTheGroup(t *testing.T) {
	group := newFake(nil)
	login := newFake(map[string]string{"password/a1": "hunter2"})
	s := migrating{group: group, login: login}
	v, ok, err := s.Get("password/a1")
	if err != nil || !ok || v.Reveal() != "hunter2" {
		t.Fatalf("got %v %v", ok, err)
	}
	if group.items["password/a1"] != "hunter2" {
		t.Fatal("the secret was not moved into the group")
	}
	if _, left := login.items["password/a1"]; left {
		t.Fatal("the login keychain still holds the secret")
	}
}

// The group's own item wins over a stale one in the login keychain, which is left alone.
func TestTheGroupsSecretIsReadFirst(t *testing.T) {
	group := newFake(map[string]string{"k": "new"})
	login := newFake(map[string]string{"k": "old"})
	v, ok, err := migrating{group: group, login: login}.Get("k")
	if err != nil || !ok || v.Reveal() != "new" {
		t.Fatalf("got %q %v %v", v.Reveal(), ok, err)
	}
}

// A secret in neither is absent, not an error.
func TestASecretInNeitherKeychainIsAbsent(t *testing.T) {
	if _, ok, err := (migrating{group: newFake(nil), login: newFake(nil)}).Get("k"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

// A login keychain that cannot be reached does not hide the miss behind an error.
func TestAnUnreachableLoginKeychainIsAMiss(t *testing.T) {
	login := newFake(nil)
	login.fail = &KeychainError{Op: "get", Status: errSecInteractionNotAllowed}
	if _, ok, err := (migrating{group: newFake(nil), login: login}).Get("k"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

// An old item whose read the owner declined in macOS's prompt holds nothing to move: the miss
// stands (the account asks for its password), and the migration goes on.
func TestADeclinedLoginKeychainPromptIsAMiss(t *testing.T) {
	login := newFake(nil)
	login.fail = &KeychainError{Op: "get", Status: errSecUserCanceled}
	if _, ok, err := (migrating{group: newFake(nil), login: login}).Get("k"); ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
}

// A login keychain that is reached but fails to read the item is an error, never taken for a
// secret that is not there (which would sign the account out).
func TestKeychainReadErrorIsAnError(t *testing.T) {
	for _, fail := range []error{&KeychainError{Op: "get", Status: -50}, errors.New("unreadable item")} {
		login := newFake(nil)
		login.fail = fail
		if _, ok, err := (migrating{group: newFake(nil), login: login}).Get("k"); ok || err == nil {
			t.Errorf("%v: got %v %v", fail, ok, err)
		}
	}
}

// When the group cannot take the secret, it stays in the login keychain and is still read.
func TestAFailedMoveKeepsTheLoginSecret(t *testing.T) {
	group := newFake(nil)
	login := newFake(map[string]string{"k": "v"})
	s := migrating{group: &failingSet{group}, login: login}
	if v, ok, err := s.Get("k"); err != nil || !ok || v.Reveal() != "v" {
		t.Fatalf("got %v %v", ok, err)
	}
	if login.items["k"] != "v" {
		t.Fatal("the login secret was removed though the move failed")
	}
}

// Set and Remove act on the group; Remove also takes away a login item never moved.
func TestRemoveTakesTheSecretFromBoth(t *testing.T) {
	group := newFake(map[string]string{"k": "new"})
	login := newFake(map[string]string{"k": "old"})
	s := migrating{group: group, login: login}
	if err := s.Remove("k"); err != nil {
		t.Fatal(err)
	}
	if len(group.items)+len(login.items) != 0 {
		t.Fatalf("left %v %v", group.items, login.items)
	}
	if err := s.Set("k", model.NewSecret("v")); err != nil || group.items["k"] != "v" || len(login.items) != 0 {
		t.Fatalf("set: %v %v %v", err, group.items, login.items)
	}
}

type failingSet struct{ *fakeStore }

func (f *failingSet) Set(string, model.Secret) error { return errors.New("no room") }

func (f *fakeStore) RemoveAll() error {
	if f.fail != nil {
		return f.fail
	}
	clear(f.items)
	return nil
}

func TestMigratingRemoveAllEmptiesTheGroupAndTheLoginKeychain(t *testing.T) {
	group := newFake(map[string]string{"password/a1": "new"})
	login := newFake(map[string]string{"password/a2": "old"})
	if err := (migrating{group: group, login: login}).RemoveAll(); err != nil {
		t.Fatal(err)
	}
	if len(group.items) != 0 || len(login.items) != 0 {
		t.Fatalf("left: group %v, login %v", group.items, login.items)
	}
}
