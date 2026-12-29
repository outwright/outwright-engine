// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"errors"
	"fmt"
)

// Kind is what went wrong talking to Graph.
type Kind int

// The kinds of failure.
const (
	// KindNet: the connection failed, or an answer never came.
	KindNet Kind = iota
	// KindToken: the caller's token function failed (Err says why: the account may need signing
	// in); nothing was sent.
	KindToken
	// KindUnauthorized: 401 after one renewal of the token.
	KindUnauthorized
	KindNotFound
	// KindForbidden: 403, the token lacks the permission (a scope not consented to).
	KindForbidden
	// KindConflict: 409, what is being made is there already.
	KindConflict
	// KindPreconditionFailed: 412, the If-Match ETag is not the server's any more.
	KindPreconditionFailed
	// KindThrottled: 429 or 503, the server asks to come back later.
	KindThrottled
	// KindStatus: any other status; Status says which.
	KindStatus
	// KindMalformed: an answer that is not the JSON Graph sends, or a request that cannot be made.
	KindMalformed
	// KindTooLarge: an answer, or a listing, past its cap.
	KindTooLarge
	// KindOffHost: a link that leaves the Graph host.
	KindOffHost
	// KindPlainRefused: plain http to anything but loopback.
	KindPlainRefused
	// KindLoop: a listing's next link leads to a page it gave before.
	KindLoop
	// KindDeltaExpired: Graph refused a delta link (410, or the code SyncStateNotFound); the sync
	// starts over.
	KindDeltaExpired
	// KindTooLargeForMIME: a MIME message or draft past Graph's request body limit; nothing was
	// sent, and it goes another way (a draft made as JSON) or not at all.
	KindTooLargeForMIME
	// KindCertificate: the server's certificate does not verify (lineconn.ErrCertificate):
	// nothing was sent over it, and trying again sends nothing safer.
	KindCertificate
	// KindUnknownHost: the server's name does not exist (lineconn.ErrUnknownHost): the setup,
	// never the network.
	KindUnknownHost
)

var kindNames = map[Kind]string{
	KindNet: "network", KindToken: "no token", KindUnauthorized: "unauthorized", KindNotFound: "not found",
	KindForbidden: "forbidden", KindConflict: "conflict", KindPreconditionFailed: "precondition failed",
	KindThrottled: "throttled", KindStatus: "status", KindMalformed: "malformed answer", KindTooLarge: "too large",
	KindOffHost: "link off the Graph host", KindPlainRefused: "plain http refused", KindLoop: "listing loops",
	KindDeltaExpired: "delta link expired", KindTooLargeForMIME: "too large for one MIME request",
	KindCertificate: "certificate does not verify", KindUnknownHost: "unknown host",
}

// Error is a failed Graph call. It never carries server text, a token or a URL.
type Error struct {
	Kind Kind
	// Status is the HTTP status, for KindStatus and KindThrottled.
	Status int
	// Code is the error body's error.code, at most maxErrorCode of its letters, digits, dots,
	// dashes and underscores; empty when it had none or another character. It is not in Error().
	Code string
	// Err is the cause, only ever the token function's error (KindToken) or the context's
	// (KindNet): a transport error names the URL, and is not kept.
	Err error
}

func (e *Error) Error() string {
	text := "graph: " + kindNames[e.Kind]
	if e.Kind == KindStatus {
		text += fmt.Sprintf(" %d", e.Status)
	}
	if e.Err != nil {
		text += ": " + e.Err.Error()
	}
	return text
}

// Unwrap is the cause.
func (e *Error) Unwrap() error { return e.Err }

// Is matches an *Error of the same kind (and status and code, when the target names them).
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Kind == e.Kind && (t.Status == 0 || t.Status == e.Status) && (t.Code == "" || t.Code == e.Code)
}

// The errors to match with errors.Is.
var (
	ErrNet                = &Error{Kind: KindNet}
	ErrToken              = &Error{Kind: KindToken}
	ErrUnauthorized       = &Error{Kind: KindUnauthorized}
	ErrNotFound           = &Error{Kind: KindNotFound}
	ErrForbidden          = &Error{Kind: KindForbidden}
	ErrConflict           = &Error{Kind: KindConflict}
	ErrPreconditionFailed = &Error{Kind: KindPreconditionFailed}
	ErrThrottled          = &Error{Kind: KindThrottled}
	ErrMalformed          = &Error{Kind: KindMalformed}
	ErrTooLarge           = &Error{Kind: KindTooLarge}
	ErrOffHost            = &Error{Kind: KindOffHost}
	ErrPlainRefused       = &Error{Kind: KindPlainRefused}
	ErrLoop               = &Error{Kind: KindLoop}
	ErrDeltaExpired       = &Error{Kind: KindDeltaExpired}
	ErrTooLargeForMIME    = &Error{Kind: KindTooLargeForMIME}
	ErrCertificate        = &Error{Kind: KindCertificate}
	ErrUnknownHost        = &Error{Kind: KindUnknownHost}
)

func fail(k Kind) error { return &Error{Kind: k} }

// MayHaveBeenDone is whether a failed call may still have been carried out: its answer lost, or
// a server failure (5xx, a 503 too, Retry-After or not: a gateway may answer so after the server
// behind it took the call) that may have come after the server took it. A 429 did not take it,
// nor did any other refusal, nor a call never sent.
func MayHaveBeenDone(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Kind {
	case KindNet:
		return true
	case KindStatus:
		return e.Status >= 500
	case KindThrottled:
		return e.Status == 503
	}
	return false
}

// failure is what a status other than 2xx means.
func failure(status int) error {
	switch status {
	case 401:
		return fail(KindUnauthorized)
	case 403:
		return fail(KindForbidden)
	case 404:
		return fail(KindNotFound)
	case 409:
		return fail(KindConflict)
	case 412:
		return fail(KindPreconditionFailed)
	case 429, 503:
		return &Error{Kind: KindThrottled, Status: status}
	}
	return &Error{Kind: KindStatus, Status: status}
}
