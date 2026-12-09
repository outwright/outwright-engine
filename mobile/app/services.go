// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// Locked is the error text a Secrets answers while the phone is locked and the keychain can't be
// read (before the first unlock): the engine sees it as locked, never as missing.
const Locked = "locked"

// ErrLocked is a secret store that is locked now: the value may well be there.
var ErrLocked = errors.New("app: the keychain is locked")

// Exists is the error text a Secrets' Add answers when a value is kept under the key already.
const Exists = "exists"

// Secrets is the phone's keychain, with the app's access group so the extension shares it. Get
// answers nil with no error when there is no value; Add keeps a value only where there is none
// (Exists when there is), so the app and the extension making one secret at once keep one.
type Secrets interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Add(key string, value []byte) error
	Remove(key string) error
}

// Notifier is the phone's notifications: info is a JSON object of strings a tap needs.
type Notifier interface {
	Schedule(id string, atUnix int64, title, body, info string) error
	Withdraw(id string) error
}

// Locale is the owner's language and region (BCP 47).
type Locale interface {
	Identifier() string
}

// Device is the phone's own name for itself ("iPhone", "iPad"), which a setup carries.
type Device interface {
	Name() string
}

// Browser shows a sign-in page in the system's sign-in sheet; it does not wait for the owner.
type Browser interface {
	Open(url string) error
}

// Attester is App Attest: a key's id, an attestation of a challenge, an assertion of one.
type Attester interface {
	KeyID() (string, error)
	Attest(keyID, challenge string) ([]byte, error)
	Assert(keyID, challenge string) ([]byte, error)
	ForgetKey()
}

// Services is what the phone gives the engine; each may be left out.
type Services struct {
	Secrets    Secrets
	Notifier   Notifier
	Locale     Locale
	Browser    Browser
	Attester   Attester
	Neighbours Neighbours
	Device     Device
}

// EmptyServices is an empty set, filled from Swift through its fields. Not named NewServices:
// gomobile would make that an Objective-C init, whose nullable return conflicts with NSObject's.
func EmptyServices() *Services { return &Services{} }

// platform is the set as the engine's platform services.
func (s *Services) platform() platform.Services {
	var p platform.Services
	if s == nil {
		return p
	}
	if s.Secrets != nil {
		p.Secrets = secrets{s.Secrets}
	}
	if s.Notifier != nil {
		p.Notify = notifier{s.Notifier}
	}
	if s.Locale != nil {
		p.Locale = locale{s.Locale}
	}
	if s.Device != nil {
		p.Device = s.Device
	}
	if s.Browser != nil {
		p.Browser = browser{s.Browser}
	}
	if s.Attester != nil {
		p.Attest = attester{s.Attester}
	}
	if s.Neighbours != nil {
		p.Neighbours = neighbours{s.Neighbours}
	}
	return p
}

type secrets struct{ s Secrets }

func (a secrets) Get(key string) (model.Secret, bool, error) {
	v, err := a.s.Get(key)
	if err != nil {
		if err.Error() == Locked {
			return model.Secret{}, false, ErrLocked
		}
		return model.Secret{}, false, errors.New("app: the keychain could not be read")
	}
	if len(v) == 0 {
		// None there (an empty value is never kept: nil may come across the bridge as empty).
		return model.Secret{}, false, nil
	}
	return model.NewSecret(string(v)), true, nil
}

func (a secrets) Set(key string, v model.Secret) error {
	if key == "" {
		return platform.ErrSecretKey
	}
	if err := a.s.Set(key, []byte(v.Reveal())); err != nil {
		return errors.New("app: the keychain could not keep it")
	}
	return nil
}

func (a secrets) Add(key string, v model.Secret) error {
	if key == "" {
		return platform.ErrSecretKey
	}
	if err := a.s.Add(key, []byte(v.Reveal())); err != nil {
		if err.Error() == Exists {
			return platform.ErrSecretExists
		}
		return errors.New("app: the keychain could not keep it")
	}
	return nil
}

func (a secrets) Remove(key string) error {
	if err := a.s.Remove(key); err != nil {
		return errors.New("app: the keychain could not remove it")
	}
	return nil
}

type notifier struct{ n Notifier }

func (a notifier) Schedule(id string, at time.Time, title, body string, info map[string]string) error {
	data, err := json.Marshal(info)
	if err != nil || info == nil {
		data = []byte("{}")
	}
	return a.n.Schedule(id, at.Unix(), title, body, string(data))
}

func (a notifier) Withdraw(id string) error { return a.n.Withdraw(id) }

type locale struct{ l Locale }

func (a locale) Locale() string { return a.l.Identifier() }

type browser struct{ b Browser }

func (a browser) Open(_ context.Context, url string) error {
	if err := platform.CheckWebAddress(url); err != nil {
		return err
	}
	return a.b.Open(url)
}

type attester struct{ a Attester }

func (a attester) KeyID(context.Context) (string, error) { return a.a.KeyID() }
func (a attester) Attest(_ context.Context, keyID, challenge string) ([]byte, error) {
	return a.a.Attest(keyID, challenge)
}
func (a attester) Assert(_ context.Context, keyID, challenge string) ([]byte, error) {
	return a.a.Assert(keyID, challenge)
}
func (a attester) ForgetKey(context.Context) { a.a.ForgetKey() }
