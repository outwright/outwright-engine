// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Services is what the daemon needs from the operating system.
type Services struct {
	Alert   Alerter
	Peers   PeerVerifier
	Secrets Secrets
	// Notify shows reminders; nil shows none.
	Notify Notifier
	// Announce shows new mail where the engine announces it itself (the Mac's daemon); nil where
	// the app announces it (the phone, whose app and notification extension claim it).
	Announce Announcer
	// Browser shows a provider's sign-in page; nil signs in to none.
	Browser Browser
	// Neighbours finds the other device of a direct setup move; nil offers no direct move
	// (ErrNoNeighbours).
	Neighbours Neighbours
	// Locale is the owner's language and region; nil is the environment's (EnvLocale).
	Locale Locale
	// Device names this device; nil is its host name (DeviceName).
	Device Device
	// Enclave is the device's security chip, which seals a small value with a key that never
	// leaves it; nil where there is none or the build uses none.
	Enclave Enclave
	// DeviceKey is the device's own signing key, in its security chip; nil where there is none.
	DeviceKey DeviceKey
	// Backups keeps the engine's home out of the device's backups; nil keeps it in them.
	Backups Backups
}

// Backups keeps a folder, and all it holds, out of the device's backups (iCloud's and a
// computer's on the phone, Time Machine's on the Mac): what the engine keeps is synced again from
// the servers, so a copy of it in a backup only exposes the mailbox.
type Backups interface {
	Exclude(dir string) error
}

// Enclave seals and unseals small values with a key that never leaves the device's security chip
// (the Secure Enclave), usable from the first unlock after a restart, on this device only. Unseal
// before the first unlock fails as the secret store's Get does then.
type Enclave interface {
	Seal(plain []byte) ([]byte, error)
	Unseal(sealed []byte) ([]byte, error)
}

// DeviceKey is a P-256 key of the device's own, made in its security chip on first use, which never
// leaves it and signs from the first unlock after a restart (ErrEnclaveLocked before it).
type DeviceKey interface {
	// PublicKey is the public key, uncompressed (X9.63, 65 bytes).
	PublicKey() ([]byte, error)
	// Sign is the ECDSA signature over the SHA-256 of message, r and s of 32 bytes each.
	Sign(message []byte) ([]byte, error)
	// Replace drops the key, one the chip no longer signs with; the next use makes another.
	Replace() error
}

// LogTaker is a service that logs what it does itself, to the engine's log once it is open.
type LogTaker interface {
	SetLog(log *slog.Logger)
}

// ErrEnclaveLocked is the security chip refusing until the first unlock after a restart: the
// value may well be there, and opens later. Any other refusal is a key that will not open again.
var ErrEnclaveLocked = errors.New("platform: the security chip is locked")

// SecretLister is a secret store that lists the keys it holds.
type SecretLister interface {
	List() ([]string, error)
}

// LocaleService is the locale to write in: the one given, else the environment's.
func (s Services) LocaleService() Locale {
	if s.Locale != nil {
		return s.Locale
	}
	return EnvLocale{}
}

// Secrets is the system's secret store, where the daemon alone keeps passwords and refresh
// tokens under keys of its own. A value is never in an error.
type Secrets interface {
	// Get is the value under key; ok is false, with no error, when there is none.
	Get(key string) (v model.Secret, ok bool, err error)
	// Set keeps v under key, in place of what was there.
	Set(key string, v model.Secret) error
	// Remove takes the value under key away; removing one that is not there is no error.
	Remove(key string) error
}

// HomeSecrets is a secret store that keeps each home's secrets apart: ForHome is the store of the
// home with the identity ("" for the owner's own home, whose store is this one). A process with
// another home never reads the owner's passwords.
type HomeSecrets interface {
	ForHome(identity string) Secrets
}

// SecretAdder is a secret store that keeps a value only where there is none, in one step:
// ErrSecretExists when one is there already. Two engines sharing the store (the app and its
// extension) making the same secret at once keep one of the two, and both read it.
type SecretAdder interface {
	Add(key string, v model.Secret) error
}

// ErrSecretExists is an Add under a key that has a value already.
var ErrSecretExists = errors.New("platform: a secret is kept under that key already")

// SecretsForgetter is a secret store that can remove every secret it keeps, for an owner who
// removes Outwright with its data. A store with none left is no error.
type SecretsForgetter interface {
	RemoveAll() error
}

// ErrSecretKey is a key the secret store cannot hold, such as an empty one.
var ErrSecretKey = errors.New("platform: not a secret key")

// Alerter asks the owner in the system's own alert, for when no verified app is connected.
type Alerter interface {
	// Confirm shows title, text and the report lines with Allow and Deny. It answers false when
	// the owner denies or dismisses it, and withdraws the alert and answers false when ctx ends.
	Confirm(ctx context.Context, title, text string, report []string) (bool, error)
}

// PeerVerifier tells one of Outwright's own apps from any other program, from what the
// operating system says about the process at the other end, never from what the client says.
type PeerVerifier interface {
	IsOurApp(conn net.Conn) bool
}

// ErrNoNotifications is a system that shows no notifications for the daemon at all: no app bundle
// to show them for, or the owner did not allow them. A Notifier's error wraps it.
var ErrNoNotifications = errors.New("platform: notifications cannot be shown")

// Announcer shows new mail as the system's own notifications, at once.
type Announcer interface {
	// Announce shows the notices in order, the last one with the sound.
	Announce(notices []Notice) error
	// Chime plays the system's alert sound once, without a notice: new mail while the owner's app
	// is in front.
	Chime()
	// AppInFront is whether the owner's Outwright app is the app in front.
	AppInFront() bool
}

// Notice is one new-mail notification: its id, its words, the thread it is grouped in (the
// account) and what a click on it needs (the account, and the message for one message).
type Notice struct {
	ID, Title, Body, Thread string
	Info                    map[string]string
}

// Notifier shows reminders as the system's own notifications.
type Notifier interface {
	// Schedule shows title and body at at (at once when at has passed), in place of anything
	// scheduled under id before. info is what a tap on it needs (a reminder's account, calendar
	// and event ids), carried as the notification's own data.
	Schedule(id string, at time.Time, title, body string, info map[string]string) error
	// Withdraw takes what is scheduled under id away, shown or not; one that is not there is no
	// error.
	Withdraw(id string) error
}
