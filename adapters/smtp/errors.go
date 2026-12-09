// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"errors"
	"fmt"
)

// Kind is why sending failed.
type Kind int

// The kinds of failure.
const (
	KindNet Kind = iota + 1
	// KindStartTLSNotOffered: STARTTLS was asked for and the server does not offer it; nothing was sent.
	KindStartTLSNotOffered
	KindAuthenticationFailed
	// KindXOAuth2NotOffered: XOAUTH2 was asked for and the server does not offer it; no token was sent.
	KindXOAuth2NotOffered
	KindRejected
	// KindSessionRefused: the server would not take a session at all (its greeting, EHLO or
	// STARTTLS refused); it said nothing about the message, which may go on a later try.
	KindSessionRefused
	// KindRecipientRejected: the server refused a recipient (RCPT TO).
	KindRecipientRejected
	KindNoRecipients
	// KindInvalidRecipient: a recipient has nothing left once what may not go in a path is taken
	// out, or is too long for one; nothing was sent.
	KindInvalidRecipient
	// KindSMTPUTF8NotOffered: an address or a header needs SMTPUTF8 and the server does not offer it.
	KindSMTPUTF8NotOffered
)

// Error is why sending failed. It carries no password or token; Text is the server's, clamped.
type Error struct {
	Kind      Kind
	Code      int
	Text      string
	Recipient string // for KindRecipientRejected
	// Status is the reply's enhanced status code (RFC 3463, "5.7.139"), where the server gave one;
	// it is kept for a refused sign-in too, whose words are not.
	Status string
	// afterData is a send whose reply to the message's data never came: the server may have
	// taken it.
	afterData bool
	Net       error
}

func (e *Error) Error() string {
	names := map[Kind]string{KindNet: "network", KindStartTLSNotOffered: "STARTTLS not offered",
		KindAuthenticationFailed: "authentication failed", KindXOAuth2NotOffered: "XOAUTH2 not offered",
		KindRejected: "rejected", KindSessionRefused: "session refused", KindRecipientRejected: "recipient refused",
		KindNoRecipients: "no recipients", KindInvalidRecipient: "invalid recipient", KindSMTPUTF8NotOffered: "SMTPUTF8 not offered"}
	switch {
	case e.Net != nil:
		return fmt.Sprintf("smtp: %s: %v", names[e.Kind], e.Net)
	case e.Code != 0:
		return fmt.Sprintf("smtp: %s: %d %s", names[e.Kind], e.Code, e.Text)
	}
	return "smtp: " + names[e.Kind]
}

func (e *Error) Unwrap() error { return e.Net }

// Retryable is whether the message is worth another try. Only a refusal of the message itself is
// final: a 5xx for it or a recipient, no recipients, a recipient that is no address, or SMTPUTF8
// missing. Anything else (a sign-in refused, a server not offering STARTTLS, an odd reply) keeps
// it, as the app's queue does, until the cause is put right.
func (e *Error) Retryable() bool {
	switch e.Kind {
	case KindRejected, KindRecipientRejected:
		return e.Code < 500 || e.Code > 599
	case KindNoRecipients, KindInvalidRecipient, KindSMTPUTF8NotOffered:
		return false
	}
	return true
}

// MayHaveBeenTaken is whether the server may have taken the message: the reply to its data never
// came. A send that failed before cannot have been.
func (e *Error) MayHaveBeenTaken() bool { return e.afterData }

// Why a reply could not be read.
var (
	ErrMalformedReply = errors.New("smtp: a malformed reply")
	ErrReplyTooLong   = errors.New("smtp: a reply of too many lines")
)

func fail(k Kind) error { return &Error{Kind: k} }

func netFail(err error) error { return &Error{Kind: KindNet, Net: err} }
