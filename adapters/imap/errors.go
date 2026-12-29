// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// Kind is why an IMAP operation failed.
type Kind int

// The kinds of failure.
const (
	KindNet Kind = iota + 1
	// KindStartTLSNotOffered is an endpoint that asked for STARTTLS and a server that did not offer
	// it; nothing was sent.
	KindStartTLSNotOffered
	KindAuthenticationFailed
	KindNo
	// KindUnavailable is a NO the server marked as passing (RFC 5530 UNAVAILABLE, SERVERBUG): it
	// could not answer now, which is not a refusal.
	KindUnavailable
	KindBad
	// KindProtocolViolation is a server that said what IMAP does not allow, or more than we accept.
	KindProtocolViolation
	KindExtensionMissing
	KindFolderMissing
	// KindCancelled is a call whose context ended while it waited for its turn; nothing was sent.
	KindCancelled
	// KindCertificate is a server whose certificate does not verify (lineconn.ErrCertificate);
	// nothing was sent over it.
	KindCertificate
	// KindUnknownHost is a server name that does not exist (lineconn.ErrUnknownHost).
	KindUnknownHost
	// KindDataBeforeTLS is a server that sent more after its STARTTLS answer, before the handshake
	// (lineconn.ErrDataBeforeTLS): what someone in the middle does to inject an answer.
	KindDataBeforeTLS
)

// Error is why an IMAP operation failed. It never carries a credential or message text: Text is
// the server's own words for a NO or BAD, at most textLimit characters, or a folder's name.
type Error struct {
	Kind Kind
	Text string
	Net  error
	// Code is the response code the server marked its NO with (UNAVAILABLE or SERVERBUG for
	// KindUnavailable; OVERQUOTA, NOPERM and the like for KindNo), upper case; empty for none.
	Code string
	// Command is the verb of the command the server refused ("APPEND", "UID MOVE"); empty when
	// the error is no answer to one.
	Command string
}

const textLimit = 200

func (e *Error) Error() string {
	names := map[Kind]string{KindNet: "network", KindStartTLSNotOffered: "STARTTLS not offered", KindAuthenticationFailed: "authentication failed",
		KindNo: "refused", KindUnavailable: "unavailable", KindBad: "bad command", KindProtocolViolation: "protocol violation",
		KindExtensionMissing: "extension missing", KindFolderMissing: "folder missing", KindCancelled: "cancelled",
		KindCertificate: "certificate does not verify", KindUnknownHost: "unknown host", KindDataBeforeTLS: "data before TLS"}
	switch {
	case e.Net != nil:
		return fmt.Sprintf("imap: %s: %v", names[e.Kind], e.Net)
	case e.Text != "":
		return fmt.Sprintf("imap: %s: %s", names[e.Kind], e.Text)
	}
	return "imap: " + names[e.Kind]
}

// Is matches an error of the same kind: errors.Is(err, imap.ErrProtocolViolation).
func (e *Error) Is(target error) bool {
	var t *Error
	return errors.As(target, &t) && t.Kind == e.Kind && t.Text == "" && t.Net == nil
}

func (e *Error) Unwrap() error { return e.Net }

// The kinds as errors to match with errors.Is.
var (
	ErrNet                  = &Error{Kind: KindNet}
	ErrStartTLSNotOffered   = &Error{Kind: KindStartTLSNotOffered}
	ErrAuthenticationFailed = &Error{Kind: KindAuthenticationFailed}
	ErrNo                   = &Error{Kind: KindNo}
	ErrUnavailable          = &Error{Kind: KindUnavailable}
	ErrBad                  = &Error{Kind: KindBad}
	ErrProtocolViolation    = &Error{Kind: KindProtocolViolation}
	ErrExtensionMissing     = &Error{Kind: KindExtensionMissing}
	ErrFolderMissing        = &Error{Kind: KindFolderMissing}
	ErrCancelled            = &Error{Kind: KindCancelled}

	// ErrMessageGone is a message the server gave nothing of (not in the folder): a refusal of that
	// message alone, unlike a NO the server says itself.
	ErrMessageGone = &Error{Kind: KindNo, Text: "The message is not on the server"}
	// ErrRangeRefused is a range of a message the server answered with another part of it.
	ErrRangeRefused = &Error{Kind: KindNo, Text: "The server answered another part of the message"}
	// ErrRangeNil is a range of a message the server answered NIL.
	ErrRangeNil = &Error{Kind: KindNo, Text: "The server answered nothing for that part of the message"}
)

func clampText(s string) string {
	r := []rune(s)
	return string(r[:min(len(r), textLimit)])
}

// IsTemporary is whether err is a NO the server marked as passing (RFC 5530): UNAVAILABLE and
// SERVERBUG (KindUnavailable), and a full mailbox, a resource in use or a limit reached, which
// stay KindNo for every caller that takes those as a refusal of the command itself.
func IsTemporary(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch {
	case e.Kind == KindUnavailable:
		return true
	case e.Kind == KindNo:
		return e.Code == "OVERQUOTA" || e.Code == "INUSE" || e.Code == "LIMIT"
	}
	return false
}

// netError is a connection's failure: a certificate that does not verify, an unknown host and
// data sent before TLS have kinds of their own, never the network's.
func netError(err error) error {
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

// AsksToWait is whether err is a NO that asks to wait (RFC 5530 UNAVAILABLE, LIMIT, INUSE: the
// codes the client waits out itself), still so after the client's tries.
func AsksToWait(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Kind == KindNo || e.Kind == KindUnavailable) && waitCodes[e.Code]
}
