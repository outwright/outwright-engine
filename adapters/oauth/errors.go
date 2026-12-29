// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"errors"
	"fmt"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// Kind is why a sign-in or a token request failed.
type Kind int

// The kinds of failure.
const (
	// KindCancelled: the sign-in's context ended while it waited for the browser.
	KindCancelled Kind = iota + 1
	// KindTimedOut: no answer came back from the browser in time.
	KindTimedOut
	// KindWrongState: the redirect's state is not the one this sign-in sent.
	KindWrongState
	// KindRefused: the server refused; Code is the RFC 6749 error code, or "other".
	KindRefused
	// KindInvalidGrant: the refresh token or code is no longer accepted; the owner signs in again.
	KindInvalidGrant
	KindMalformed
	KindTransport
	// KindHTTP: the token endpoint answered with Status and no error code.
	KindHTTP
	// KindCertificate: the server's certificate does not verify (lineconn.ErrCertificate):
	// nothing was sent over it, and trying again sends nothing safer.
	KindCertificate
	// KindUnknownHost: the server's name does not exist (lineconn.ErrUnknownHost): the setup,
	// never the network.
	KindUnknownHost
)

// Error is why a sign-in or a token request failed. It never carries a code, a verifier, a URL's
// query or a server's own text, and of the tokens only Refresh, a secret never printed.
type Error struct {
	Kind Kind
	// Code is KindRefused's error code: one of the known RFC 6749 and OpenID Connect codes, or
	// "other".
	Code string
	// Sub is KindRefused's provider reason number, "AADSTS" and up to seven digits (Microsoft's
	// error reference), read from the error description; "" for none. Nothing else of the
	// description is kept.
	Sub string
	// Status is KindHTTP's status.
	Status int
	// Err is the cause behind KindTransport or KindCancelled (a network or context error), for
	// errors.Is; its text is not in Error().
	Err error
	// Refresh is the rotated refresh token an answer carried though the rest of it would not do
	// (RotatedRefresh): the provider may have retired the one redeemed.
	Refresh model.Secret
}

// RotatedRefresh is the refresh token err's answer carried (Error.Refresh); zero for none.
func RotatedRefresh(err error) model.Secret {
	var e *Error
	if errors.As(err, &e) {
		return e.Refresh
	}
	return model.Secret{}
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindCancelled:
		return "oauth: sign-in cancelled"
	case KindTimedOut:
		return "oauth: no answer from the sign-in in time"
	case KindWrongState:
		return "oauth: the sign-in answer does not belong to this sign-in"
	case KindRefused:
		return fmt.Sprintf("oauth: the sign-in was refused (%s)", e.Code)
	case KindInvalidGrant:
		return "oauth: the sign-in has expired; sign in again"
	case KindMalformed:
		return "oauth: malformed sign-in answer"
	case KindTransport:
		return "oauth: the sign-in is unreachable"
	case KindHTTP:
		return fmt.Sprintf("oauth: the sign-in answered HTTP %d", e.Status)
	case KindCertificate:
		return "oauth: the sign-in server's certificate does not verify"
	case KindUnknownHost:
		return "oauth: no such sign-in server"
	}
	return "oauth: sign-in failed"
}

// Is matches an error of the same kind (and code, when the target names one):
// errors.Is(err, oauth.ErrInvalidGrant).
func (e *Error) Is(target error) bool {
	var t *Error
	return errors.As(target, &t) && t.Kind == e.Kind && (t.Code == "" || t.Code == e.Code) && (t.Sub == "" || t.Sub == e.Sub) && (t.Status == 0 || t.Status == e.Status)
}

func (e *Error) Unwrap() error { return e.Err }

// The kinds as errors to match with errors.Is.
var (
	ErrCancelled    = &Error{Kind: KindCancelled}
	ErrTimedOut     = &Error{Kind: KindTimedOut}
	ErrWrongState   = &Error{Kind: KindWrongState}
	ErrRefused      = &Error{Kind: KindRefused}
	ErrInvalidGrant = &Error{Kind: KindInvalidGrant}
	ErrMalformed    = &Error{Kind: KindMalformed}
	ErrTransport    = &Error{Kind: KindTransport}
	ErrHTTP         = &Error{Kind: KindHTTP}
	ErrCertificate  = &Error{Kind: KindCertificate}
	ErrUnknownHost  = &Error{Kind: KindUnknownHost}
)

func fail(k Kind) *Error { return &Error{Kind: k} }

// knownCodes are the RFC 6749 (sections 4.1.2.1 and 5.2) and OpenID Connect error codes kept as
// they are; anything else becomes "other", so a server cannot put its own text in an error.
var knownCodes = map[string]bool{
	"invalid_request": true, "invalid_client": true, "unauthorized_client": true, "unsupported_grant_type": true,
	"invalid_scope": true, "access_denied": true, "unsupported_response_type": true, "server_error": true,
	"temporarily_unavailable": true, "interaction_required": true, "login_required": true, "consent_required": true,
	"account_selection_required": true, "invalid_resource": true, "expired_token": true,
	"authorization_pending": true, "slow_down": true,
}

// reasonNumber is the provider's reason number in an error description: "AADSTS" and one to seven
// digits, "" for none.
func reasonNumber(description string) string {
	const prefix = "AADSTS"
	i := strings.Index(description, prefix)
	if i < 0 {
		return ""
	}
	end := i + len(prefix)
	for end < len(description) && end-i-len(prefix) < 7 && description[end] >= '0' && description[end] <= '9' {
		end++
	}
	if end == i+len(prefix) {
		return ""
	}
	return description[i:end]
}

// refusal is the error for a server's error code; its description gives only the reason number.
func refusal(code, description string) *Error {
	if code == "invalid_grant" {
		return fail(KindInvalidGrant)
	}
	if !knownCodes[code] {
		code = "other"
	}
	return &Error{Kind: KindRefused, Code: code, Sub: reasonNumber(description)}
}
