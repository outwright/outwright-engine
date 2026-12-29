// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package failure is the one classification of a failure (model.FailureClass), read from the
// error itself: the adapters' errors by their kind, status and code, and a service's own failure
// where its own kind settles it (Owned). The journal, the attention items, the account's state and
// the services read it, never a code string; every protocol maps into it here and nowhere else.
package failure

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// Owned is a service's own failure (mail's, the calendars' and contacts'), which settles its class
// itself where its own kind does (a change given up, something held here that cannot be used, a
// sign-in gone); ok false leaves the class to the error it wraps.
type Owned interface {
	OwnClass() (class model.FailureClass, ok bool)
}

// maxDepth bounds how far into an error's wrapping Of looks.
const maxDepth = 32

// Of is how err stands; FailureNone for nil. The outermost error that settles a class settles it:
// a service's own kind first, then the protocol's error under it. An error nothing settles (one no
// adapter made) is passing, as the store's or the keychain's failure of the moment is.
func Of(err error) model.FailureClass {
	if err == nil {
		return model.FailureNone
	}
	if class, ok := settle(err, 0); ok {
		return class
	}
	return model.FailurePassing
}

// settle is the class of err or of what it wraps, looked for from the outside in.
func settle(err error, depth int) (model.FailureClass, bool) {
	if err == nil || depth > maxDepth {
		return model.FailureNone, false
	}
	if o, ok := err.(Owned); ok {
		if class, ok := o.OwnClass(); ok {
			return class, true
		}
	}
	if class, ok := classOf(err); ok {
		return class, true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return settle(u.Unwrap(), depth+1)
	case interface{ Unwrap() []error }:
		for _, inner := range u.Unwrap() {
			if class, ok := settle(inner, depth+1); ok {
				return class, true
			}
		}
	}
	return model.FailureNone, false
}

// classOf is the class err itself settles, not looking into what it wraps.
func classOf(err error) (model.FailureClass, bool) {
	switch e := err.(type) {
	case *imap.Error:
		return imapClass(e), true
	case *smtp.Error:
		return smtpClass(e), true
	case *graph.Error:
		return graphClass(e)
	case *dav.Error:
		return davClass(e), true
	case *jmap.HTTPError:
		return statusClass(e.Status), true
	case *jmap.MethodError:
		return methodClass(e.Type), true
	case *oauth.Error:
		switch e.Kind {
		case oauth.KindCertificate:
			return model.FailureOwner, true
		case oauth.KindUnknownHost:
			return model.FailurePassing, true
		}
	}
	switch err {
	case context.Canceled, context.DeadlineExceeded:
		return model.FailurePassing, true
	case accounts.ErrNoPassword, accounts.ErrNeedsSignIn, jmap.ErrAuth:
		return model.FailureSignIn, true
	case jmap.ErrCertificate:
		return model.FailureOwner, true
	case jmap.ErrUnknownHost, jmap.ErrTransport, jmap.ErrTimeout, jmap.ErrCancelled, jmap.ErrSessionStale, jmap.ErrCannotCalculate,
		jmap.ErrStateMismatch:
		return model.FailurePassing, true
	case jmap.ErrMalformed, jmap.ErrRefused, jmap.ErrNotFound, jmap.ErrTooLarge,
		store.ErrNoSuchFolder, store.ErrNoSuchMessage, store.ErrBlockedSendersFull:
		return model.FailureRefused, true
	}
	return model.FailureNone, false
}

// imapClass: a refused sign-in waits for the owner; a connection that cannot be made safely (no
// STARTTLS offered, a certificate that does not verify, data sent before TLS) is the owner's to
// settle (the account's setup, or someone in the middle: either way trying again sends nothing
// safer, and it never falls back to plain), and so is a BAD to the sign-in; a command the server
// cannot parse or an extension it lacks fails the same again; anything else (the connection, a server name that does not exist,
// which a device with no network is told too, a NO, a folder gone, an answer out of shape) may
// mend.
func imapClass(e *imap.Error) model.FailureClass {
	switch e.Kind {
	case imap.KindAuthenticationFailed:
		return model.FailureSignIn
	case imap.KindStartTLSNotOffered, imap.KindCertificate, imap.KindDataBeforeTLS:
		return model.FailureOwner
	case imap.KindBad:
		if imap.SignInCommand(e.Command) {
			return model.FailureOwner
		}
		return model.FailureRefused
	case imap.KindExtensionMissing:
		return model.FailureRefused
	}
	return model.FailurePassing
}

// smtpClass: a refused sign-in (535, 534) waits for the owner; the account's setup (no STARTTLS
// or XOAUTH2 offered, encryption required, 538, a sign-in the server will not take as it is made:
// 504, 530, 500, no mechanism we speak) and a connection that cannot be made safely (as imapClass)
// are the owner's to settle; a refusal of the message
// itself (a 5xx for it or a recipient, no recipients, a recipient that is no address, SMTPUTF8
// missing) is for good; anything else (the connection, a server name that does not exist, a session refused, a 4xx such as a sign-in
// the server could not take now, 454) may mend, and the message is kept for it.
func smtpClass(e *smtp.Error) model.FailureClass {
	switch e.Kind {
	case smtp.KindAuthenticationFailed:
		return model.FailureSignIn
	case smtp.KindStartTLSNotOffered, smtp.KindXOAuth2NotOffered, smtp.KindEncryptionRequired, smtp.KindCertificate,
		smtp.KindDataBeforeTLS, smtp.KindAuthSetup:
		return model.FailureOwner
	case smtp.KindNoRecipients, smtp.KindInvalidRecipient, smtp.KindSMTPUTF8NotOffered:
		return model.FailureRefused
	case smtp.KindRejected, smtp.KindRecipientRejected:
		if e.Code >= 500 && e.Code <= 599 {
			return model.FailureRefused
		}
	}
	return model.FailurePassing
}

// graphClass: a token that could not be had is what kept it (its cause: a sign-in gone), else the
// network; a 401 after the one renewal waits for a sign-in; a 403 (a permission not consented to,
// an organization's block), a link off Graph's host, plain http and a certificate that does not
// verify are the owner's to settle; a delta link Graph no longer knows starts the sync over; the
// connection, a host that does not exist (as imapClass), a throttle and a status that says to come
// back are passing; any other refusal is for good.
func graphClass(e *graph.Error) (model.FailureClass, bool) {
	switch e.Kind {
	case graph.KindToken:
		if e.Err != nil {
			return model.FailureNone, false
		}
		return model.FailurePassing, true
	case graph.KindNet, graph.KindUnknownHost, graph.KindThrottled, graph.KindDeltaExpired:
		return model.FailurePassing, true
	case graph.KindUnauthorized:
		return model.FailureSignIn, true
	case graph.KindForbidden, graph.KindOffHost, graph.KindPlainRefused, graph.KindCertificate:
		return model.FailureOwner, true
	case graph.KindStatus:
		return statusClass(e.Status), true
	}
	return model.FailureRefused, true
}

// davClass: a refused password waits for a sign-in; plain http, a redirect off the trusted hosts and
// a certificate that does not verify are the owner's to settle; a sync token the server no longer
// knows starts the sync over; the connection, a host that does not exist (as imapClass) and a
// status that says to come back are passing; any other answer about the
// request (not found, a precondition, a refusal, a status, an answer that does not read or is past
// a cap) is for good.
func davClass(e *dav.Error) model.FailureClass {
	switch e.Kind {
	case dav.KindNet, dav.KindUnknownHost, dav.KindTokenInvalid:
		return model.FailurePassing
	case dav.KindUnauthorized:
		return model.FailureSignIn
	case dav.KindPlainRefused, dav.KindOffDomainRedirect, dav.KindCertificate:
		return model.FailureOwner
	case dav.KindStatus:
		return statusClass(e.Status)
	}
	return model.FailureRefused
}

// statusClass is an HTTP status's class: a refused credential waits for a sign-in; a timeout, a
// resource locked, a throttle and the server's own failure (5xx) are passing; any other is for
// good.
func statusClass(status int) model.FailureClass {
	switch {
	case status == http.StatusUnauthorized:
		return model.FailureSignIn
	case status == http.StatusRequestTimeout, status == http.StatusLocked, status == http.StatusTooManyRequests,
		status >= 500:
		return model.FailurePassing
	}
	return model.FailureRefused
}

// methodClass is a JMAP method error's class (RFC 8620 §3.6.2): the server unavailable or failing,
// or a state that moved meanwhile, are passing; any other is what the server answers again.
func methodClass(kind string) model.FailureClass {
	switch kind {
	case "serverUnavailable", "serverFail", "stateMismatch":
		return model.FailurePassing
	}
	return model.FailureRefused
}

// AsksToWait is whether err is its server asking to come back later, which is what a throttle
// (HTTP 429, Graph's throttle), a 503 to a call safe to repeat, and an IMAP NO [UNAVAILABLE],
// [LIMIT] or [INUSE] say by contract: the call is tried again, and nothing more is asked of the
// server now. A 503 to a call not safe to repeat (repeatable false: an import, a send) may come
// after the server, or the one behind a gateway, took it: it is no ask to wait, and what tries it
// again looks for what it made first. An SMTP 421 or 451 asks to wait whatever the command: a coded
// answer says nothing was taken. A 5xx or a SERVERBUG is an ordinary failure, which may last.
func AsksToWait(err error, repeatable bool) bool {
	var se *smtp.Error
	if errors.As(err, &se) {
		return se.Code == 421 || se.Code == 451
	}
	var ge *graph.Error
	if errors.As(err, &ge) {
		return ge.Kind == graph.KindThrottled && (ge.Status != http.StatusServiceUnavailable || repeatable)
	}
	var h *jmap.HTTPError
	if errors.As(err, &h) {
		return waitStatus(h.Status, repeatable)
	}
	var de *dav.Error
	if errors.As(err, &de) {
		return de.Kind == dav.KindStatus && waitStatus(de.Status, repeatable)
	}
	return imap.AsksToWait(err)
}

// waitStatus is an HTTP status that asks to wait: a 429, or a 503 to a call safe to repeat.
func waitStatus(status int, repeatable bool) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable && repeatable
}

// graphNames are Graph failures' names in a code, one table for mail, the calendars and contacts.
var graphNames = map[graph.Kind]string{
	graph.KindNet: "net", graph.KindToken: "net", graph.KindUnauthorized: "unauthorized", graph.KindNotFound: "not_found",
	graph.KindForbidden: "forbidden", graph.KindConflict: "conflict", graph.KindPreconditionFailed: "precondition_failed",
	graph.KindThrottled: "throttled", graph.KindStatus: "status", graph.KindMalformed: "malformed",
	graph.KindTooLarge: "too_large", graph.KindOffHost: "off_host", graph.KindPlainRefused: "plain_refused",
	graph.KindLoop: "loop", graph.KindDeltaExpired: "delta_expired", graph.KindTooLargeForMIME: "too_large_for_mime",
	graph.KindCertificate: "certificate", graph.KindUnknownHost: "unknown_host",
}

// GraphCode is a Graph failure's name in a code: "throttled", "status.503"; "malformed" for an
// error that is no Graph failure. Graph's own error code is not in it.
func GraphCode(err error) string {
	var ge *graph.Error
	if !errors.As(err, &ge) {
		return "malformed"
	}
	name, ok := graphNames[ge.Kind]
	if !ok {
		return "malformed"
	}
	if ge.Kind == graph.KindStatus {
		name += "." + strconv.Itoa(ge.Status)
	}
	return name
}
