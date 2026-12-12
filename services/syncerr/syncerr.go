// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package syncerr is the failure of a calendar or contact sync, or of a queued change, as both
// services name it: which part failed (the DAV server, Graph, the store, the credential), its
// stable code, and whether another try is worth making.
package syncerr

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/services/accounts"
)

// Kind is which part of a sync failed.
type Kind int

// The kinds of failure.
const (
	// KindDAV is the DAV server's failure; Err is the *dav.Error.
	KindDAV Kind = iota + 1
	// KindStore is the store failing.
	KindStore
	// KindNoPassword is an account with no password in the secret store.
	KindNoPassword
	// KindNeedsSignIn is an OAuth account whose sign-in is gone.
	KindNeedsSignIn
	// KindSecrets is the secret store refusing.
	KindSecrets
	// KindCancelled is a sync whose context ended, or a syncer retired.
	KindCancelled
	// KindGraph is Graph's failure; Err is the *graph.Error.
	KindGraph
)

// Of is what syncs (calendars, contacts): each service's failures are of a type of their own, an
// Error of its Of, and its name begins their text.
type Of interface{ SyncOf() string }

// Error is why a sync or a queued change failed. It never carries a password, a server's words or
// an item's text: what it says is its Code.
type Error[O Of] struct {
	Kind Kind
	Err  error
}

func (e *Error[O]) Error() string {
	var of O
	return of.SyncOf() + ": " + e.Code()
}

// Unwrap is the DAV or Graph adapter's error, or the store's.
func (e *Error[O]) Unwrap() error { return e.Err }

// Is matches an Error of the same service and kind.
func (e *Error[O]) Is(target error) bool {
	t, ok := target.(*Error[O])
	return ok && t.Kind == e.Kind
}

// Code is the failure's stable name, as Swift's ErrorCode names it (`dav.status.503`,
// `dav.precondition_failed`, `no_password`).
func (e *Error[O]) Code() string {
	switch e.Kind {
	case KindDAV:
		return "dav." + davCode(e.Err)
	case KindStore:
		return "store"
	case KindNoPassword:
		return "no_password"
	case KindNeedsSignIn:
		return "needs_sign_in"
	case KindSecrets:
		return "secrets"
	case KindCancelled:
		return "cancelled"
	case KindGraph:
		return "graph." + graphCode(e.Err)
	}
	return "unknown"
}

// Retryable is whether another try is worth making without the owner doing anything: false when
// the owner must act (no password, a sign-in gone, an address that sends the password nowhere it
// may go).
func (e *Error[O]) Retryable() bool {
	switch e.Kind {
	case KindNoPassword, KindNeedsSignIn:
		return false
	case KindDAV:
		var de *dav.Error
		if errors.As(e.Err, &de) {
			return de.Kind != dav.KindPlainRefused && de.Kind != dav.KindOffDomainRedirect
		}
	case KindGraph:
		return graphRetryable(e.Err)
	}
	return true
}

var davCodes = map[dav.Kind]string{
	dav.KindNet: "net", dav.KindPlainRefused: "plain_refused", dav.KindUnauthorized: "unauthorized",
	dav.KindNotFound: "not_found", dav.KindPreconditionFailed: "precondition_failed",
	dav.KindAttendeeChangeRefused: "attendee_change_refused", dav.KindTokenInvalid: "token_invalid",
	dav.KindOffDomainRedirect: "off_domain_redirect", dav.KindStatus: "status", dav.KindMalformed: "malformed",
	dav.KindTooLarge: "too_large",
}

func davCode(err error) string {
	var de *dav.Error
	if !errors.As(err, &de) {
		return "malformed"
	}
	name, ok := davCodes[de.Kind]
	if !ok {
		return "malformed"
	}
	if de.Kind == dav.KindStatus {
		name += "." + strconv.Itoa(de.Status)
	}
	return name
}

var graphCodes = map[graph.Kind]string{
	graph.KindNet: "net", graph.KindToken: "net", graph.KindUnauthorized: "unauthorized", graph.KindNotFound: "not_found",
	graph.KindForbidden: "forbidden", graph.KindConflict: "conflict", graph.KindPreconditionFailed: "precondition_failed",
	graph.KindThrottled: "throttled", graph.KindStatus: "status", graph.KindMalformed: "malformed",
	graph.KindTooLarge: "too_large", graph.KindOffHost: "off_host", graph.KindPlainRefused: "plain_refused",
	graph.KindLoop: "too_large",
}

// graphCode is a Graph failure's name: "throttled", "status.503".
func graphCode(err error) string {
	var ge *graph.Error
	if !errors.As(err, &ge) {
		return "malformed"
	}
	name, ok := graphCodes[ge.Kind]
	if !ok {
		return "malformed"
	}
	if ge.Kind == graph.KindStatus {
		name += "." + strconv.Itoa(ge.Status)
	}
	return name
}

// graphRetryable: Graph's failures are worth another try, but for a link off its host or plain
// http, which the same setup meets again.
func graphRetryable(err error) bool {
	var ge *graph.Error
	return !errors.As(err, &ge) || (ge.Kind != graph.KindOffHost && ge.Kind != graph.KindPlainRefused)
}

// ended is whether err is a context's end.
func ended(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// DAV is a DAV call's failure as an Error: a context's end is cancelled, anything not the DAV
// adapter's a malformed answer.
func DAV[O Of](err error) error {
	if err == nil {
		return nil
	}
	var se *Error[O]
	if errors.As(err, &se) {
		return se
	}
	if ended(err) {
		return &Error[O]{Kind: KindCancelled, Err: err}
	}
	var de *dav.Error
	if !errors.As(err, &de) {
		err = dav.ErrMalformed
	}
	return &Error[O]{Kind: KindDAV, Err: err}
}

// Store is the store's failure as an Error; a context's end is cancelled.
func Store[O Of](err error) error {
	switch {
	case err == nil:
		return nil
	case ended(err):
		return &Error[O]{Kind: KindCancelled, Err: err}
	}
	return &Error[O]{Kind: KindStore, Err: err}
}

// Credential is a credential that could not be had, as an Error: no password, a sign-in gone, a
// context's end, else the secret store refusing.
func Credential[O Of](err error) error {
	switch {
	case errors.Is(err, accounts.ErrNoPassword):
		return &Error[O]{Kind: KindNoPassword}
	case errors.Is(err, accounts.ErrNeedsSignIn):
		return &Error[O]{Kind: KindNeedsSignIn}
	case ended(err):
		return &Error[O]{Kind: KindCancelled, Err: err}
	}
	return &Error[O]{Kind: KindSecrets}
}

// Graph is a Graph call's failure as an Error: a 401 after the one renewal, or a token that cannot
// be had because the sign-in is gone, is a sign-in needed; a renewal that failed otherwise is the
// network.
func Graph[O Of](err error) error {
	if err == nil {
		return nil
	}
	var se *Error[O]
	if errors.As(err, &se) {
		return se
	}
	switch {
	case errors.Is(err, accounts.ErrNeedsSignIn), errors.Is(err, graph.ErrUnauthorized):
		return &Error[O]{Kind: KindNeedsSignIn, Err: err}
	case ended(err):
		return &Error[O]{Kind: KindCancelled, Err: err}
	}
	var ge *graph.Error
	if !errors.As(err, &ge) || ge.Kind == graph.KindToken {
		return &Error[O]{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNet}}
	}
	return &Error[O]{Kind: KindGraph, Err: ge}
}

// DAVKind is the DAV failure's kind; 0 for an error that is none.
func DAVKind[O Of](err error) dav.Kind {
	var se *Error[O]
	if !errors.As(err, &se) || se.Kind != KindDAV {
		return 0
	}
	var de *dav.Error
	if !errors.As(se.Err, &de) {
		return 0
	}
	return de.Kind
}

// GraphKind is the Graph failure's kind, and whether err is one.
func GraphKind[O Of](err error) (graph.Kind, bool) {
	var se *Error[O]
	if !errors.As(err, &se) || se.Kind != KindGraph {
		return 0, false
	}
	var ge *graph.Error
	if !errors.As(se.Err, &ge) {
		return 0, false
	}
	return ge.Kind, true
}

// StopsTheRound is a failure every other collection would meet too: the connection or the
// sign-in.
func StopsTheRound[O Of](err error) bool {
	k := DAVKind[O](err)
	return k == dav.KindNet || k == dav.KindUnauthorized || errors.Is(err, &Error[O]{Kind: KindCancelled})
}

// IsServerTrouble is a failure on the server's side: not the connection, not the sign-in, not the
// account's setup (a redirect off the trusted hosts, plain http, an answer past a cap), not the
// store. Those stop a queue without counting against the change.
func IsServerTrouble[O Of](err error) bool {
	switch DAVKind[O](err) {
	case dav.KindNotFound, dav.KindPreconditionFailed, dav.KindAttendeeChangeRefused, dav.KindTokenInvalid,
		dav.KindStatus, dav.KindMalformed:
		return true
	}
	return false
}

// IsGraphTrouble is a failure on Graph's side, not the connection, the sign-in, a cap or the store.
func IsGraphTrouble[O Of](err error) bool {
	k, ok := GraphKind[O](err)
	if !ok {
		return false
	}
	switch k {
	case graph.KindNotFound, graph.KindForbidden, graph.KindConflict, graph.KindPreconditionFailed, graph.KindStatus,
		graph.KindMalformed:
		return true
	}
	return false
}

// IsPassing is the server's trouble of the moment: a throttle (429), maintenance (503) or a timeout
// (408) from a DAV server, Graph's throttle (429, 503) or timeout. It never counts against a change,
// which waits and is tried again, as one the connection failed is. Any other 5xx is the server's own
// failure, which may be lasting (a body it cannot parse), so it counts, spaced by TryGap.
func IsPassing[O Of](err error) bool {
	if DAVKind[O](err) == dav.KindStatus {
		var de *dav.Error
		return errors.As(err, &de) && passingStatus(de.Status)
	}
	var ge *graph.Error
	if _, ok := GraphKind[O](err); !ok || !errors.As(err, &ge) {
		return false
	}
	return ge.Kind == graph.KindThrottled || (ge.Kind == graph.KindStatus && ge.Status == 408)
}

// passingStatus is an HTTP status that says to come back later: a timeout (408), a throttle (429)
// or maintenance (503).
func passingStatus(status int) bool {
	return status == 408 || status == 429 || status == 503
}

// TryGap is how far apart a change's tries against err are counted: an hour for the server's own
// failure (a 5xx IsPassing leaves, which a server may give a change for good), so a passing one
// rarely fails the change while a lasting one fails it in the end and the queue goes on; ten
// minutes for other trouble.
func TryGap[O Of](err error) time.Duration {
	if serverFailure[O](err) {
		return time.Hour
	}
	return 10 * time.Minute
}

// serverFailure is a 5xx from a DAV server or Graph that IsPassing does not take.
func serverFailure[O Of](err error) bool {
	if IsPassing[O](err) {
		return false
	}
	var de *dav.Error
	if DAVKind[O](err) == dav.KindStatus && errors.As(err, &de) {
		return de.Status >= 500
	}
	var ge *graph.Error
	if k, ok := GraphKind[O](err); ok && k == graph.KindStatus && errors.As(err, &ge) {
		return ge.Status >= 500
	}
	return false
}
