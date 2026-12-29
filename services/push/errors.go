// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"strconv"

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
	// ErrSignIn: the mail server refused the account's password while push was set up. It is
	// no refusal of push: the owner putting the password right mends it.
	ErrSignIn = errors.New("push: the mail server refused the sign-in")
	// ErrJMAP: a JMAP server refused push.
	ErrJMAP = errors.New("push: JMAP push failed")
	// ErrServerRefused: the mail server refused to set up push.
	ErrServerRefused = errors.New("push: mail server refused push setup")
	// ErrNotSetUp: the mail server took the setup, but nothing came back from it.
	ErrNotSetUp = errors.New("push: mail server not set up for push")
	// ErrUnknownAddress: a push address that is not one of the relay's (pasted, or gone since).
	ErrUnknownAddress = errors.New("push: not a known push address")
	// ErrNoRelayAccess: a renewal that needs the relay, for a device not registered there.
	ErrNoRelayAccess = errors.New("push: the device is not registered at the relay")
	// ErrHandle: a server-side handle the method cannot read.
	ErrHandle = errors.New("push: the server-side handle does not read")
)

// refusals are the failures trying again will not mend.
var refusals = []error{relay.ErrLimit, relay.ErrRefused, ErrJMAP, ErrNoDeviceToken, ErrUnsupported, ErrServerRefused,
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
	// CodeNotOffered: this build offers no push (no relay, or no way to prove the app to it).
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
	// CodeRelayRefused: our relay refused the app: a fault of ours (its token, the relay's
	// configuration), never the mail server's.
	CodeRelayRefused = "push_relay_refused"
	// CodeRelayFailed: our relay answered 5xx or something that is not its protocol: a fault of
	// ours, tried again with backoff.
	CodeRelayFailed = "push_relay_failed"
	// CodeProviderRefused: the mail provider (Microsoft Graph) answered a request of ours with a 400
	// or a malformed answer: a fault of ours, tried again with backoff.
	CodeProviderRefused = "push_provider_refused"
	// CodeUnknownAddress: an address that is not one of the relay's, or one gone since.
	CodeUnknownAddress = "unknown_address"
)

// Code is the push command code of err; "" for a failure that has none (the command's
// <name>_failed).
func Code(err error) string {
	var faulted *FaultedError
	if errors.As(err, &faulted) && faulted.Code != "" {
		return faulted.Code
	}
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
	case errors.Is(err, relay.ErrRefused):
		return CodeRelayRefused
	case httpStatus(err) >= 500 || errors.Is(err, relay.ErrMalformed):
		return CodeRelayFailed
	case IsRefusal(err):
		return CodeRefused
	}
	return ""
}

// renewCode is the journal's code of a failure renewal met: renew.<cause>.
func renewCode(err error) string {
	switch {
	case errors.Is(err, relay.ErrLimit):
		return "renew.limit"
	case httpStatus(err) != 0:
		return "renew.relay." + strconv.Itoa(httpStatus(err))
	case errors.Is(err, ErrMailServer):
		return "renew.mail_server"
	case errors.Is(err, ErrSignIn):
		return "renew.sign_in"
	case errors.Is(err, ErrNotSetUp):
		return "renew.not_set_up"
	case IsRefusal(err):
		return "renew.refused"
	}
	return "renew.unknown"
}

// The fault kinds this package reports (protocol.md's fault broadcast).
const (
	faultRelayRefused = "push.relay.refused"
	faultRelayServer  = "push.relay.server"
)

// relayFault is the fault of ours err is, if it is one: our relay refusing the app, or
// answering 5xx or what is not its protocol. Never a refused password or the mail server's.
func relayFault(err error) (kind, detail string, ok bool) {
	switch {
	case err == nil:
		return "", "", false
	case errors.Is(err, relay.ErrRefused):
		return faultRelayRefused, "relay refused the app", true
	case httpStatus(err) >= 500:
		return faultRelayServer, "relay answered status " + strconv.Itoa(httpStatus(err)), true
	case errors.Is(err, relay.ErrMalformed):
		return faultRelayServer, "relay answered something that is not its protocol", true
	}
	return "", "", false
}

// FaultedError is err, a failure of push, found to be a fault of ours by the method that met it
// (Graph answering a request of ours with a 400, or refusing a permission we did not ask for): Kind
// and Detail go in the fault broadcast, Code (if any) is the command's code in place of err's.
// It reads as Err does.
type FaultedError struct {
	Kind, Detail, Code string
	Err                error
}

// Faulted is err marked as a fault of ours.
func Faulted(err error, kind, detail, code string) error {
	return &FaultedError{Kind: kind, Detail: detail, Code: code, Err: err}
}

func (e *FaultedError) Error() string { return e.Err.Error() }

// Unwrap is the failure itself.
func (e *FaultedError) Unwrap() error { return e.Err }

// reportFault tells Config.Fault of err when it is a fault of ours (relayFault, FaultedError).
func (s *Service) reportFault(err error) {
	var faulted *FaultedError
	if errors.As(err, &faulted) {
		s.cfg.Fault.Report(faulted.Kind, faulted.Detail)
		return
	}
	if kind, detail, ok := relayFault(err); ok {
		s.cfg.Fault.Report(kind, detail)
	}
}
