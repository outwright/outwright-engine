// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// FailureClass is how a failure stands, whatever the protocol: whether it mends by itself, waits
// for the owner to sign in, is refused for good, or is the owner's to settle. It is what the
// journal, the attention items and the services read; a failure's code only names it.
type FailureClass string

// The classes. The zero value is no failure.
const (
	// FailureNone is no failure: what worked.
	FailureNone FailureClass = ""
	// FailurePassing mends by itself: the connection, a throttle, the server's own failure of the
	// moment. It is tried again with backoff.
	FailurePassing FailureClass = "passing"
	// FailureSignIn waits for the owner to sign in: no password, a sign-in gone, a password or a
	// token the server refused.
	FailureSignIn FailureClass = "sign_in"
	// FailureRefused is refused for good: the same try fails the same way (a command the server
	// cannot parse, a message or a recipient refused, something held here that cannot be used).
	FailureRefused FailureClass = "refused"
	// FailureOwner is the owner's to settle, past a sign-in: the account's setup (plain http, a
	// redirect off the trusted hosts, a server that offers no encryption), a permission or an
	// organization's block, a change given up.
	FailureOwner FailureClass = "owner"
)

// Retryable is whether the failure is worth another try without the owner doing anything.
func (c FailureClass) Retryable() bool { return c == FailurePassing }

// ParseFailureClass is s as a class, and whether it is one ("" is FailureNone).
func ParseFailureClass(s string) (FailureClass, bool) {
	switch c := FailureClass(s); c {
	case FailureNone, FailurePassing, FailureSignIn, FailureRefused, FailureOwner:
		return c, true
	}
	return FailureNone, false
}
