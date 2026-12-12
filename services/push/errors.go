// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/adapters/relay"
)

// Why push could not be done, beside the relay's own errors (relay.Err*, *relay.HTTPError). No
// error carries a secret or a URL path.
var (
	// ErrNoDeviceToken: push was asked for before APNs gave the app a device token.
	ErrNoDeviceToken = errors.New("push: no device token yet")
	// ErrStorage: the push settings or keys could not be kept (the store or the secret store).
	ErrStorage = errors.New("push: push settings could not be saved")
	// ErrMailServer: the account's mail server could not be reached for push.
	ErrMailServer = errors.New("push: mail server unreachable for push")
	// ErrUnsupported: no push method of this build offers push for the account.
	ErrUnsupported = errors.New("push: no push for this mail server")
	// ErrJMAP: a JMAP server refused push.
	ErrJMAP = errors.New("push: JMAP push failed")
	// ErrServerRefused: the mail server refused to set up push.
	ErrServerRefused = errors.New("push: mail server refused push setup")
	// ErrNotSetUp: the mail server took the setup, but nothing came back from it.
	ErrNotSetUp = errors.New("push: mail server not set up for push")
	// ErrUnknownAddress: a push address that is not one of the relay's (pasted, or gone since).
	ErrUnknownAddress = errors.New("push: not a known push address")
)

// refusals are the failures trying again will not mend.
var refusals = []error{relay.ErrLimit, relay.ErrAttest, ErrJMAP, ErrNoDeviceToken, ErrUnsupported, ErrServerRefused,
	ErrNotSetUp, ErrUnknownAddress}

// IsRefusal is whether trying again will not mend err: the relay or the mail server said no (a
// status of 400 to 499 but 408 included). A method's own refusal wraps one of the errors above.
func IsRefusal(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	for _, r := range refusals {
		if errors.Is(err, r) {
			return true
		}
	}
	return httpStatus(err) >= 400 && httpStatus(err) < 500 && httpStatus(err) != 408
}

// errAttestHere is App Attest failing on this device (no key, or no assertion now): a relay
// refusal of the device's attestation as far as a command's code goes, but no word that the relay
// lost the device, which is kept.
var errAttestHere = fmt.Errorf("%w on this device", relay.ErrAttest)

// finalRefusals are the answers renewal takes as a lasting no: the relay's limit, a mail server
// that refuses push, no method offering it any more, an address the relay no longer has. Every
// other failure while push is made again is passing (an App Attest error, a relay 403 or other
// 4xx, a server that did not prove itself in time), and the account stays on.
var finalRefusals = []error{relay.ErrLimit, ErrJMAP, ErrServerRefused, ErrUnsupported, ErrUnknownAddress}

// isFinalRefusal is whether renewal takes err as a lasting no and switches the account's push off.
func isFinalRefusal(err error) bool {
	if err == nil {
		return false
	}
	for _, r := range finalRefusals {
		if errors.Is(err, r) {
			return true
		}
	}
	return false
}

// httpStatus is the relay's status in err, 0 for none.
func httpStatus(err error) int {
	var h *relay.HTTPError
	if errors.As(err, &h) {
		return h.Status
	}
	return 0
}

// isGoneAtRelay is a relay answer that it no longer knows the device or the subscription.
func isGoneAtRelay(err error) bool {
	s := httpStatus(err)
	return s == 401 || s == 404
}

// The codes a push command fails with, beside the protocol's own, for the app to tell apart.
const (
	// CodeNotOffered: this build offers no push (no relay, or no attestation on this system).
	CodeNotOffered = "push_not_offered"
	// CodeNoDeviceToken: APNs has not given the app a device token yet; tried again shortly.
	CodeNoDeviceToken = "no_device_token"
	// CodeUnsupported: no push method offers push for the account's mail server.
	CodeUnsupported = "push_unsupported"
	// CodeLimit: the relay's subscription limit for the device is reached.
	CodeLimit = "push_limit"
	// CodeNotSetUp: the mail server took the setup, but nothing came back (its setup guide helps).
	CodeNotSetUp = "push_not_set_up"
	// CodeRefused: the mail server or the relay refused push for good.
	CodeRefused = "push_refused"
	// CodeUnknownAddress: an address that is not one of the relay's, or one gone since.
	CodeUnknownAddress = "unknown_address"
)

// Code is the push command code of err; "" for a failure that has none (the command's
// <name>_failed).
func Code(err error) string {
	switch {
	case errors.Is(err, ErrNoDeviceToken):
		return CodeNoDeviceToken
	case errors.Is(err, ErrUnsupported):
		return CodeUnsupported
	case errors.Is(err, relay.ErrLimit):
		return CodeLimit
	case errors.Is(err, ErrNotSetUp):
		return CodeNotSetUp
	case errors.Is(err, ErrUnknownAddress):
		return CodeUnknownAddress
	case IsRefusal(err):
		return CodeRefused
	}
	return ""
}
