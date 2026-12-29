// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"errors"
	"slices"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// migrating is the secrets of a build with an access group, over those an earlier release kept in
// the login keychain: a secret missing from the group is read from the login keychain, rewritten
// into the group and taken out of the login keychain, so an upgrade keeps every secret.
type migrating struct {
	group platform.Secrets
	login platform.Secrets
}

// ForHome is the secrets of another home than the owner's own, kept apart in the group and the
// login keychain alike (keychain.ForHome); "" is the owner's home, these secrets.
func (m migrating) ForHome(identity string) platform.Secrets {
	if identity == "" {
		return m
	}
	return migrating{group: forHome(m.group, identity), login: forHome(m.login, identity)}
}

// forHome is s for the home with the identity, where s keeps homes apart (a keychain).
func forHome(s platform.Secrets, identity string) platform.Secrets {
	if h, ok := s.(platform.HomeSecrets); ok {
		return h.ForHome(identity)
	}
	return s
}

// Get is the value under key, from the group, else moved there from the login keychain.
func (m migrating) Get(key string) (model.Secret, bool, error) {
	v, ok, err := m.group.Get(key)
	if err != nil || ok {
		return v, ok, err
	}
	old, ok, err := m.login.Get(key)
	if err != nil {
		// A login keychain that cannot be reached, or an item whose read the owner declined in
		// macOS's prompt, holds nothing to move: the account asks for its password as for one
		// never kept. Any other failure is one, never taken for a secret that is not there.
		var ke *KeychainError
		if errors.As(err, &ke) && (ke.Unreachable() || ke.Declined()) {
			return model.Secret{}, false, nil
		}
		return model.Secret{}, false, err
	}
	if !ok {
		return model.Secret{}, false, nil // nothing to move: the group's miss stands
	}
	if err := m.group.Set(key, old); err == nil {
		_ = m.login.Remove(key) // a leftover is moved again, harmlessly, next time
	}
	return old, true, nil
}

// Set keeps v under key in the group.
func (m migrating) Set(key string, v model.Secret) error { return m.group.Set(key, v) }

// Remove takes the value under key out of the group and any copy left in the login keychain; a
// login keychain that cannot be reached holds nothing to take.
func (m migrating) Remove(key string) error {
	err := m.login.Remove(key)
	var ke *KeychainError
	if errors.As(err, &ke) && ke.Unreachable() {
		err = nil
	}
	return errors.Join(m.group.Remove(key), err)
}

// RemoveAll empties the group and the login keychain; a login keychain that cannot be reached
// holds nothing to take.
func (m migrating) RemoveAll() error {
	var errs []error
	for i, store := range []platform.Secrets{m.group, m.login} {
		f, ok := store.(platform.SecretsForgetter)
		if !ok {
			errs = append(errs, errors.New("darwin: a keychain that cannot remove all"))
			continue
		}
		err := f.RemoveAll()
		var ke *KeychainError
		if i == 1 && errors.As(err, &ke) && ke.Unreachable() {
			err = nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Add keeps v under key in the group only when neither keeps one: platform.ErrSecretExists when one does.
func (m migrating) Add(key string, v model.Secret) error {
	// A secret the login keychain kept moves into the group here, and is the one kept.
	if _, ok, err := m.Get(key); err != nil {
		return err
	} else if ok {
		return platform.ErrSecretExists
	}
	adder, ok := m.group.(platform.SecretAdder)
	if !ok {
		return errors.New("darwin: a keychain that cannot add")
	}
	return adder.Add(key, v)
}

// List is every key in the group or the login keychain, once each.
func (m migrating) List() ([]string, error) {
	var keys []string
	for i, store := range []platform.Secrets{m.group, m.login} {
		l, ok := store.(platform.SecretLister)
		if !ok {
			return nil, errors.New("darwin: a keychain that cannot list")
		}
		some, err := l.List()
		var ke *KeychainError
		if i == 1 && errors.As(err, &ke) && ke.Unreachable() {
			continue // a login keychain out of reach holds nothing to list
		}
		if err != nil {
			return nil, err
		}
		for _, k := range some {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	return keys, nil
}
