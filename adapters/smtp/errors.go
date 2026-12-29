// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// Kind is why sending failed.
type Kind int

// The kinds of failure.
const (
	KindNet Kind = iota + 1
	// KindStartTLSNotOffered: STARTTLS was asked for and the server does not offer it; nothing was sent.
	KindStartTLSNotOffered
	KindAuthenticationFailed
	// KindXOAuth2NotOffered: XOAUTH2 or OAUTHBEARER was asked for and the server does not offer it;
	// no token was sent.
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
	// KindEncryptionRequired: the server would take the sign-in only over a stronger encryption
	// than the connection's (RFC 4954's 538): the account's setup, not its password.
	KindEncryptionRequired
	// KindCertificate: the server's certificate does not verify (lineconn.ErrCertificate);
	// nothing was sent over it.
	KindCertificate
	// KindUnknownHost: the server's name does not exist (lineconn.ErrUnknownHost).
	KindUnknownHost
	// KindDataBeforeTLS: the server sent more after its STARTTLS answer, before the handshake
	// (lineconn.ErrDataBeforeTLS): what someone in the middle does to inject a reply.
	KindDataBeforeTLS
	// KindAuthSetup: the server will not take a sign-in as it is made here: an AUTH answered
	// outside a sign-in's own answers (504 mechanism unsupported, 530, 500), or no mechanism we
	// speak offered. The account's setup, never its password, and never the message's.
	KindAuthSetup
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
	// Command is the verb of the command the reply answered (MAIL, RCPT, DATA, EHLO, AUTH), "" when
	// none was sent.
	Command string
	// afterData is a send whose reply to the message's data never came: the server may have
	// taken it.
	afterData bool
	// Delivered are the recipients (as Send was given them) an earlier transaction of the send
	// delivered to before this one failed: the server has the message for them.
	Delivered []string
	Net       error
}

func (e *Error) Error() string {
	names := map[Kind]string{KindNet: "network", KindStartTLSNotOffered: "STARTTLS not offered",
		KindAuthenticationFailed: "authentication failed", KindXOAuth2NotOffered: "XOAUTH2 not offered",
		KindRejected: "rejected", KindSessionRefused: "session refused", KindRecipientRejected: "recipient refused",
		KindNoRecipients: "no recipients", KindInvalidRecipient: "invalid recipient", KindSMTPUTF8NotOffered: "SMTPUTF8 not offered",
		KindEncryptionRequired: "encryption required", KindCertificate: "certificate does not verify",
		KindUnknownHost: "unknown host", KindDataBeforeTLS: "data before TLS", KindAuthSetup: "sign-in not as offered"}
	switch {
	case e.Net != nil:
		return fmt.Sprintf("smtp: %s: %v", names[e.Kind], e.Net)
	case e.Code != 0:
		return fmt.Sprintf("smtp: %s: %d %s", names[e.Kind], e.Code, e.Text)
	}
	return "smtp: " + names[e.Kind]
}

func (e *Error) Unwrap() error { return e.Net }

// MayHaveBeenTaken is whether the server may have taken the message: the reply to its data never
// came. A send that failed before cannot have been.
func (e *Error) MayHaveBeenTaken() bool { return e.afterData }

// DeliveredTo are the recipients err's send delivered to before it failed (Error.Delivered); none
// for any other error.
func DeliveredTo(err error) []string {
	var e *Error
	if errors.As(err, &e) {
		return e.Delivered
	}
	return nil
}

// Why a reply could not be read.
var (
	ErrMalformedReply = errors.New("smtp: a malformed reply")
	ErrReplyTooLong   = errors.New("smtp: a reply of too many lines")
)

func fail(k Kind) error { return &Error{Kind: k} }

// netFail is a connection's failure: a certificate that does not verify, an unknown host and data
// sent before TLS have kinds of their own, never the network's.
func netFail(err error) error {
	kind := KindNet
	switch {
	case errors.Is(err, lineconn.ErrCertificate):
		kind = KindCertificate
	case errors.Is(err, lineconn.ErrUnknownHost):
		kind = KindUnknownHost
	case errors.Is(err, lineconn.ErrDataBeforeTLS):
		kind = KindDataBeforeTLS
	}
	return &Error{Kind: kind, Net: err}
}
