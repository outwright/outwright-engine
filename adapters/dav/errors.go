// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// Kind is why a DAV request failed (the cases of Sources/OutwrightDAV/DAVError.swift).
type Kind int

// The kinds of failure.
const (
	// KindNet: the connection failed, was cut, timed out or was cancelled.
	KindNet Kind = iota + 1
	// KindPlainRefused: plain http to a host that is not this computer, or from https to http;
	// refused before the request.
	KindPlainRefused
	// KindUnauthorized: the server refused the user and password.
	KindUnauthorized
	KindNotFound
	// KindPreconditionFailed: the resource changed on the server since its ETag was read (412).
	KindPreconditionFailed
	// KindAttendeeChangeRefused: the server refused an attendee's change to what the organiser
	// controls (RFC 6638 › 3.2.2.1, allowed-attendee-scheduling-object-change), whatever its status.
	KindAttendeeChangeRefused
	// KindTokenInvalid: the server no longer knows the sync token; sync again from scratch.
	KindTokenInvalid
	// KindOffDomainRedirect: a credentialed request was redirected to a host outside the trusted
	// ones; not followed.
	KindOffDomainRedirect
	// KindStatus: an HTTP status that means nothing more particular.
	KindStatus
	// KindMalformed: the answer could not be read.
	KindMalformed
	// KindTooLarge: the answer is past a cap in limits.go.
	KindTooLarge
	// KindCertificate: the server's certificate does not verify (lineconn.ErrCertificate):
	// nothing was sent over it, and trying again sends nothing safer.
	KindCertificate
	// KindUnknownHost: the server's name does not exist (lineconn.ErrUnknownHost): the account's
	// setup, never the network.
	KindUnknownHost
)

var kindNames = map[Kind]string{KindNet: "network", KindPlainRefused: "plain HTTP refused", KindUnauthorized: "unauthorized",
	KindNotFound: "not found", KindPreconditionFailed: "precondition failed", KindAttendeeChangeRefused: "attendee change refused",
	KindTokenInvalid: "sync token invalid", KindOffDomainRedirect: "redirect off the trusted hosts", KindStatus: "status",
	KindMalformed: "malformed answer", KindTooLarge: "answer too large", KindCertificate: "certificate does not verify",
	KindUnknownHost: "unknown host"}

func (k Kind) String() string {
	if name, ok := kindNames[k]; ok {
		return name
	}
	return "kind " + strconv.Itoa(int(k))
}

// Error is why a DAV request failed. It never carries a credential, nor a request's path or
// query.
type Error struct {
	Kind Kind
	// Status is the HTTP status of KindStatus.
	Status int
	// Host is where KindOffDomainRedirect would have gone.
	Host string
	// Condition is the precondition or postcondition a refusal names in its DAV:error body (RFC
	// 4918 §16): its element's local name in lower case ("need-privileges",
	// "valid-calendar-data"); "" for none.
	Condition string
	// Err is the cause of KindNet.
	Err error
}

func (e *Error) Error() string {
	switch {
	case e.Kind == KindStatus:
		return "dav: status " + strconv.Itoa(e.Status)
	case e.Kind == KindOffDomainRedirect:
		return "dav: " + e.Kind.String() + ": " + e.Host
	case e.Err != nil:
		return fmt.Sprintf("dav: %s: %v", e.Kind, e.Err)
	}
	return "dav: " + e.Kind.String()
}

func (e *Error) Unwrap() error { return e.Err }

// Is matches an *Error of the same kind; a target's Status or Host, when set, must match too.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return t.Kind == e.Kind && (t.Status == 0 || t.Status == e.Status) && (t.Host == "" || t.Host == e.Host)
}

// The errors to match with errors.Is.
var (
	ErrNet                   = &Error{Kind: KindNet}
	ErrPlainRefused          = &Error{Kind: KindPlainRefused}
	ErrUnauthorized          = &Error{Kind: KindUnauthorized}
	ErrNotFound              = &Error{Kind: KindNotFound}
	ErrPreconditionFailed    = &Error{Kind: KindPreconditionFailed}
	ErrAttendeeChangeRefused = &Error{Kind: KindAttendeeChangeRefused}
	ErrTokenInvalid          = &Error{Kind: KindTokenInvalid}
	ErrOffDomainRedirect     = &Error{Kind: KindOffDomainRedirect}
	ErrStatus                = &Error{Kind: KindStatus}
	ErrMalformed             = &Error{Kind: KindMalformed}
	ErrTooLarge              = &Error{Kind: KindTooLarge}
	ErrCertificate           = &Error{Kind: KindCertificate}
	ErrUnknownHost           = &Error{Kind: KindUnknownHost}
)

func fail(k Kind) error { return &Error{Kind: k} }

func statusError(status int) error { return &Error{Kind: KindStatus, Status: status} }

// netError is a failed connection. Its cause loses the request's URL (Go's *url.Error carries it
// whole): a feed's path or query can be its key.
func netError(err error) error {
	var uerr *url.Error
	for range 8 {
		if !errors.As(err, &uerr) {
			break
		}
		err = uerr.Err
	}
	switch lineconn.SetupFault(err) {
	case lineconn.ErrCertificate:
		return &Error{Kind: KindCertificate, Err: err}
	case lineconn.ErrUnknownHost:
		return &Error{Kind: KindUnknownHost, Err: err}
	}
	return &Error{Kind: KindNet, Err: err}
}

// maxCondition bounds a condition's name, and maxConditionBody the body it is looked for in.
const (
	maxCondition     = 64
	maxConditionBody = 64 << 10
)

// Condition is the condition a refusal's DAV:error body names (RFC 4918 §16): the local name of
// the error element's first child, in lower case, when it is made of letters, digits and '-' only
// and at most maxCondition long; "" for a body that is no DAV:error or names none. Nothing else
// of the body is read.
func Condition(body []byte) string {
	if len(body) == 0 || len(body) > maxConditionBody {
		return ""
	}
	d := xml.NewDecoder(bytes.NewReader(body))
	d.Strict = false
	inError := false
	for range 64 {
		t, err := d.Token()
		if err != nil {
			return ""
		}
		start, ok := t.(xml.StartElement)
		if !ok {
			continue
		}
		if !inError {
			if start.Name.Space != "DAV:" || start.Name.Local != "error" {
				return ""
			}
			inError = true
			continue
		}
		return conditionName(start.Name.Local)
	}
	return ""
}

// conditionName is name in lower case when it has a condition's shape; "" otherwise.
func conditionName(name string) string {
	if name == "" || len(name) > maxCondition {
		return ""
	}
	name = strings.ToLower(name)
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return ""
		}
	}
	return name
}
