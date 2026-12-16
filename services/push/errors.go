// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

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

// finalRefusals are the answers renewal takes as a lasting no whatever else: the relay's limit, a
// mail server that refuses push, no method offering it any more, an address the relay no longer
// has. Of the rest, only what a wait can mend is tried again (mendedByWaiting in retry.go).
var finalRefusals = []error{relay.ErrLimit, ErrJMAP, ErrServerRefused, ErrUnsupported, ErrUnknownAddress}

// isFinalRefusal is whether err is a lasting no whatever else (finalRefusals); failed keeps every
// other failure no wait mends as refused too.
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

// maxAttestCode bounds an attester's code.
const maxAttestCode = 64

// attestCode is the App Attest failure's code at the end of err's text ("attest.<call>.<reason>"
// in square brackets, the platform's): lower-case letters, digits, '_', '.' and '-' only; "" for
// none.
func attestCode(err error) string {
	if err == nil {
		return ""
	}
	text := strings.TrimRight(err.Error(), " \n")
	if !strings.HasSuffix(text, "]") {
		return ""
	}
	text = text[:len(text)-1]
	open := strings.LastIndexByte(text, '[')
	if open < 0 {
		return ""
	}
	code := text[open+1:]
	if len(code) > maxAttestCode || !strings.HasPrefix(code, "attest.") {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
			return ""
		}
	}
	return code
}

// attestReason is the reason of an attester's code (its last part: "invalid_key" of
// "attest.assert.invalid_key"); "" for none.
func attestReason(err error) string {
	code := attestCode(err)
	return code[strings.LastIndexByte(code, '.')+1:]
}

// isUnusableKey is an attester's failure that rules the key out, so a fresh key is tried in the
// same go: an attestation or assertion App Attest refused for any reason that names no wait and
// no lack of App Attest (Apple's server unavailable, no answer in time, App Attest not offered
// here). A key the system no longer has, one another install of the app made (the keychain
// outlives the app), a failure of no kind it names: a fresh key costs one try, and one refused
// too is a lasting no. Never a failure to find the key (a locked keychain).
func isUnusableKey(err error) bool {
	code := attestCode(err)
	if !strings.HasPrefix(code, "attest.attest.") && !strings.HasPrefix(code, "attest.assert.") {
		return false
	}
	reason := attestReason(err)
	return reason != "server_unavailable" && reason != "timeout" && reason != "feature_unsupported"
}

// isRelayAttestRefusal is the relay refusing an attestation or assertion (its 403), not App
// Attest failing on this device: the attester's failures all carry its code (PhoneAttester's
// AttestFailure), so one without is the relay's.
func isRelayAttestRefusal(err error) bool {
	return errors.Is(err, relay.ErrAttest) && attestCode(err) == ""
}

// attestFailed is the attester's err as push fails with it, its text (and code) kept: App Attest
// failing on this device (errAttestHere), but a key it will not use is the relay's device
// refused (relay.ErrAttest), registered again with a fresh key.
func attestFailed(err error) error {
	if isUnusableKey(err) {
		return fmt.Errorf("%w: %w", relay.ErrAttest, err)
	}
	return fmt.Errorf("%w: %w", errAttestHere, err)
}

// renewCode is the journal's code of a failure renewal met: renew.<cause>.
func renewCode(err error) string {
	if code := attestCode(err); code != "" {
		return "renew." + code
	}
	switch {
	case errors.Is(err, relay.ErrLimit):
		return "renew.limit"
	case httpStatus(err) != 0:
		return "renew.relay." + strconv.Itoa(httpStatus(err))
	case errors.Is(err, ErrMailServer):
		return "renew.mail_server"
	case errors.Is(err, ErrNotSetUp):
		return "renew.not_set_up"
	case IsRefusal(err):
		return "renew.refused"
	}
	return "renew.unknown"
}
