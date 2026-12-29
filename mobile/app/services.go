// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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

// KeychainError is a keychain call on the phone that failed, with the OSStatus it answered (0
// when the phone's answer named none); it never carries a value or the phone's own text.
type KeychainError struct {
	Op     string
	Status int32
}

func (e *KeychainError) Error() string {
	if e.Status == 0 {
		return "app: the keychain could not " + e.Op
	}
	return "app: the keychain could not " + e.Op + ": OSStatus " + strconv.FormatInt(int64(e.Status), 10)
}

// keychainError is the phone's failure as the engine keeps it: the OSStatus its text ends with
// ("the keychain answered -25308"), and nothing else of that text.
func keychainError(op string, err error) *KeychainError {
	text := err.Error()
	if i := strings.LastIndexByte(text, ' '); i >= 0 {
		text = text[i+1:]
	}
	status, perr := strconv.ParseInt(text, 10, 32)
	if perr != nil {
		status = 0
	}
	return &KeychainError{Op: op, Status: int32(status)}
}

// Secrets is the phone's keychain, with the app's access group so the extension shares it. Get
// answers nil with no error when there is no value; Add keeps a value only where there is none
// (Exists when there is), so the app and the extension making one secret at once keep one. Keys is
// every key it holds, each on a line of its own.
type Secrets interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Add(key string, value []byte) error
	Remove(key string) error
	Keys() (string, error)
}

// Enclave is the phone's security chip (the Secure Enclave): it seals and unseals a small value
// with a key that never leaves it, and answers Locked before the first unlock.
type Enclave interface {
	Seal(plain []byte) ([]byte, error)
	Unseal(sealed []byte) ([]byte, error)
}

// DeviceKey is the phone's own P-256 key in its security chip, as platform.DeviceKey has it; it
// answers Locked before the first unlock.
type DeviceKey interface {
	PublicKey() ([]byte, error)
	Sign(message []byte) ([]byte, error)
	Replace() error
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

// Backups keeps a folder out of the phone's backups (iCloud's and a computer's).
type Backups interface {
	Exclude(dir string) error
}

// Services is what the phone gives the engine; each may be left out.
type Services struct {
	Secrets    Secrets
	Notifier   Notifier
	Locale     Locale
	Browser    Browser
	Neighbours Neighbours
	Device     Device
	Enclave    Enclave
	DeviceKey  DeviceKey
	Backups    Backups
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
	if s.Neighbours != nil {
		p.Neighbours = neighbours{s.Neighbours}
	}
	if s.Enclave != nil {
		p.Enclave = enclave{s.Enclave}
	}
	if s.DeviceKey != nil {
		p.DeviceKey = deviceKey{s.DeviceKey}
	}
	if s.Backups != nil {
		p.Backups = s.Backups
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
		return model.Secret{}, false, keychainError("be read", err)
	}
	if len(v) == 0 {
		// None there (an empty value is never kept: nil may come across the bridge as empty).
		return model.Secret{}, false, nil
	}
	return model.NewSecret(string(v)), true, nil
}

func (a secrets) Set(key string, v model.Secret) error {
	if !keyable(key) {
		return platform.ErrSecretKey
	}
	if err := a.s.Set(key, []byte(v.Reveal())); err != nil {
		return keychainError("keep it", err)
	}
	return nil
}

func (a secrets) Add(key string, v model.Secret) error {
	if !keyable(key) {
		return platform.ErrSecretKey
	}
	if err := a.s.Add(key, []byte(v.Reveal())); err != nil {
		if err.Error() == Exists {
			return platform.ErrSecretExists
		}
		return keychainError("keep it", err)
	}
	return nil
}

// List is every key the keychain holds.
func (a secrets) List() ([]string, error) {
	lines, err := a.s.Keys()
	if err != nil {
		if err.Error() == Locked {
			return nil, ErrLocked
		}
		return nil, keychainError("list its keys", err)
	}
	return keyList(lines), nil
}

// RemoveAll removes every key the keychain holds, each tried whatever became of the others.
func (a secrets) RemoveAll() error {
	keys, err := a.List()
	if err != nil {
		return err
	}
	var failed []error
	for _, key := range keys {
		failed = append(failed, a.Remove(key))
	}
	return errors.Join(failed...)
}

// keyList is the keys of Keys' answer, one a line, without the empty lines.
func keyList(lines string) []string {
	var keys []string
	for key := range strings.SplitSeq(lines, "\n") {
		if key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// keyable is whether the keychain can hold key and list it back: not empty, no line break or NUL.
func keyable(key string) bool { return key != "" && !strings.ContainsAny(key, "\n\x00") }

type enclave struct{ e Enclave }

// errChipLocked is the phone's chip before the first unlock: locked as the keychain is, and the
// platform's lock of the chip, which a sealing store tells from a key that never opens.
var errChipLocked = fmt.Errorf("%w: %w", ErrLocked, platform.ErrEnclaveLocked)

func (a enclave) Seal(plain []byte) ([]byte, error) {
	sealed, err := a.e.Seal(plain)
	if err != nil {
		if err.Error() == Locked {
			return nil, errChipLocked
		}
		return nil, keychainError("seal it", err)
	}
	return sealed, nil
}

func (a enclave) Unseal(sealed []byte) ([]byte, error) {
	plain, err := a.e.Unseal(sealed)
	if err != nil {
		if err.Error() == Locked {
			return nil, errChipLocked
		}
		return nil, keychainError("unseal it", err)
	}
	return plain, nil
}

type deviceKey struct{ k DeviceKey }

// failed is the phone's failure of its key as the engine keeps it: locked, or the keychain's.
func (deviceKey) failed(op string, err error) error {
	if err.Error() == Locked {
		return errChipLocked
	}
	return keychainError(op, err)
}

func (a deviceKey) PublicKey() ([]byte, error) {
	public, err := a.k.PublicKey()
	if err != nil {
		return nil, a.failed("give the device's key", err)
	}
	return public, nil
}

func (a deviceKey) Sign(message []byte) ([]byte, error) {
	signature, err := a.k.Sign(message)
	if err != nil {
		return nil, a.failed("sign it", err)
	}
	return signature, nil
}

func (a deviceKey) Replace() error {
	if err := a.k.Replace(); err != nil {
		return a.failed("replace the device's key", err)
	}
	return nil
}

func (a secrets) Remove(key string) error {
	if err := a.s.Remove(key); err != nil {
		return keychainError("remove it", err)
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
