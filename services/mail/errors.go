// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"strconv"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// ErrorKind is which part of a synchronisation failed.
type ErrorKind int

// The kinds of failure.
const (
	KindIMAP ErrorKind = iota + 1
	KindSMTP
	// KindStore is the store failing, or something held in it that cannot be used.
	KindStore
	// KindNoPassword is an account with no password in the secret store.
	KindNoPassword
	// KindNeedsSignIn is an OAuth account whose sign-in is gone: nothing is asked of the server
	// until the owner signs in again.
	KindNeedsSignIn
	// KindSecrets is the secret store refusing.
	KindSecrets
	// KindActionAbandoned is a queued change whose message was never found on the server, given
	// up after several tries.
	KindActionAbandoned
	// KindCancelled is a synchronisation whose context ended.
	KindCancelled
	// KindDAV is a calendar's or the contacts' server failing (CalDAV, CardDAV): Err is the
	// calendar's or the contacts' own error over the DAV adapter's, and its Code is the code.
	KindDAV
	// KindFolderChangeRefused is a folder change the server refused for good (or kept putting off
	// past maxAttempts), undone here.
	KindFolderChangeRefused
	// KindGraph is Graph's mail failing: Err is the *graph.Error, or Detail says what of Graph
	// mail could not be had or sent (DetailMailBlocked, DetailSeveralSubmissions, DetailProtectedTooLarge, DetailSubmissionOff, …).
	KindGraph
	// KindJMAP is JMAP's mail failing: Err is the JMAP adapter's error.
	KindJMAP
)

// Store details: what of the store could not be used.
const (
	DetailNoSuchFolder    = "no_such_folder"
	DetailNoSuchMessage   = "no_such_message"
	DetailNotOnServer     = "not_on_server"
	DetailDraftUnreadable = "draft_unreadable"
	// DetailBodyLost: a body fetched to be read was let go of again before it could be.
	DetailBodyLost = "body_lost"
)

// Graph details: what of Graph mail could not be had.
const (
	// DetailMailBlocked is an account consented to mail whose organization blocks it: not tried
	// again until the next refresh, and never a sign-in again.
	DetailMailBlocked = "mail_blocked"
	// DetailSeveralSubmissions is a protected message whose protection makes several
	// submissions: Graph cannot be trusted to keep such a message's MIME as made, so it is not sent.
	DetailSeveralSubmissions = "several_submissions"
	// DetailProtectedTooLarge is a signed or encrypted message past Graph's MIME request limit.
	DetailProtectedTooLarge = "protected_too_large"
	// DetailProtectionKeyMissing is a protected message whose inline form lacks a recipient's key.
	DetailProtectionKeyMissing = "protection_key_missing"
	// DetailMaybeSent is a send whose answer was lost, its draft gone from Graph, never found in
	// the Outbox or Sent Items: it may have gone.
	DetailMaybeSent = "maybe_sent"
	// DetailSubmissionOff is a message only SMTP submission can carry, from a mailbox with SMTP
	// sign-in turned off.
	DetailSubmissionOff = "submission_off"
	// DetailSubmissionNotGranted is a message only SMTP submission can carry, from an account
	// whose sign-in never consented to it.
	DetailSubmissionNotGranted = "submission_not_granted"
	// DetailSubmissionFailed is SMTP submission for a message Graph cannot carry failing in a way
	// worth another try (its server out of reach, its reply lost); Err is the SMTP error. It says
	// nothing of Graph, so the account is not offline for it.
	DetailSubmissionFailed = "submission_failed"
)

// graphSendRefusals are the Graph details that refuse one message for good: the message's, not
// the account's.
var graphSendRefusals = map[string]bool{DetailSeveralSubmissions: true, DetailProtectedTooLarge: true,
	DetailProtectionKeyMissing: true, DetailMaybeSent: true, DetailSubmissionOff: true, DetailSubmissionNotGranted: true}

// SyncError is why a synchronisation or a queued change failed. It never carries a password,
// a token, a server's words or message text: what it says is its Code.
type SyncError struct {
	Kind ErrorKind
	// Detail narrows a store failure (DetailNoSuchFolder, …) or a Graph one (DetailMailBlocked,
	// …); "" otherwise.
	Detail string
	// Err is the protocol's own error (an *imap.Error, *smtp.Error or *graph.Error), or the store's.
	Err error
	// Area is the part of the account that failed, as the journal names it: AreaCalendar or
	// AreaContacts; "" is mail.
	Area string
}

// The parts of an account a SyncError names, as the journal names them.
const (
	AreaMail     = "mail"
	AreaCalendar = "calendar"
	AreaContacts = "contacts"
)

// The errors to match with errors.Is.
var (
	ErrNoPassword      = &SyncError{Kind: KindNoPassword}
	ErrNeedsSignIn     = &SyncError{Kind: KindNeedsSignIn}
	ErrActionAbandoned = &SyncError{Kind: KindActionAbandoned}
	ErrCancelled       = &SyncError{Kind: KindCancelled}
	ErrNoSuchFolder    = &SyncError{Kind: KindStore, Detail: DetailNoSuchFolder}
	ErrNoSuchMessage   = &SyncError{Kind: KindStore, Detail: DetailNoSuchMessage}
	ErrNotOnServer     = &SyncError{Kind: KindStore, Detail: DetailNotOnServer}
	ErrMailBlocked     = &SyncError{Kind: KindGraph, Detail: DetailMailBlocked}
)

func (e *SyncError) Error() string { return "mail: " + e.Code() }

// Unwrap is the protocol's or the store's error.
func (e *SyncError) Unwrap() error { return e.Err }

// Is matches a SyncError of the same kind (and detail, when the target names one).
func (e *SyncError) Is(target error) bool {
	t, ok := target.(*SyncError)
	return ok && t.Kind == e.Kind && (t.Detail == "" || t.Detail == e.Detail)
}

// Code is the failure's stable name, the protocol's failure code: Swift's ErrorCode names in
// snake_case, from the outermost to the innermost, with any status number kept
// (`imap.net.timeout`, `smtp.recipient_rejected.550`, `no_password`). Nothing a server or a
// message said is in it.
func (e *SyncError) Code() string {
	switch e.Kind {
	case KindIMAP:
		return "imap." + imapCode(e.Err)
	case KindSMTP:
		return "smtp." + smtpCode(e.Err)
	case KindStore:
		if e.Detail != "" {
			return "store." + e.Detail
		}
		return "store"
	case KindNoPassword:
		return "no_password"
	case KindNeedsSignIn:
		return "needs_sign_in"
	case KindSecrets:
		return "secrets"
	case KindFolderChangeRefused:
		return "folder_change_refused"
	case KindActionAbandoned:
		return "action_abandoned"
	case KindCancelled:
		return "cancelled"
	case KindDAV:
		if c, ok := e.Err.(interface{ Code() string }); ok {
			return c.Code()
		}
		return "dav"
	case KindGraph:
		if e.Detail != "" {
			return "graph." + e.Detail
		}
		return "graph." + graphCode(e.Err)
	case KindJMAP:
		return "jmap." + jmapCode(e.Err)
	}
	return "unknown"
}

// logged is the failure's attributes for a log line: its code, Graph's own error code when it
// has one (a code of Graph's, never its text), and what lies under a failure of the store (cause).
func (e *SyncError) logged() []any {
	attrs := []any{"area", cmp.Or(e.Area, AreaMail), "code", e.Code()}
	var ge *graph.Error
	if errors.As(e.Err, &ge) && ge.Code != "" {
		attrs = append(attrs, "graph_code", ge.Code)
	}
	if c := cause(context.Background(), e); c != "" {
		attrs = append(attrs, "cause", c)
	}
	return attrs
}

// Retryable is whether another try is worth making without the owner doing anything: false
// only when the same try would fail the same way (a command the server cannot parse, a message
// refused for good, a draft that will not read) or the owner must act (no password, a sign-in
// gone, a change given up).
func (e *SyncError) Retryable() bool {
	switch e.Kind {
	case KindIMAP:
		var ie *imap.Error
		if errors.As(e.Err, &ie) {
			return ie.Kind != imap.KindBad && ie.Kind != imap.KindExtensionMissing
		}
		return true
	case KindSMTP:
		var se *smtp.Error
		if errors.As(e.Err, &se) {
			return se.Retryable()
		}
		return true
	case KindStore:
		return e.Detail == ""
	case KindNoPassword, KindNeedsSignIn, KindActionAbandoned, KindFolderChangeRefused:
		return false
	case KindDAV:
		if r, ok := e.Err.(interface{ Retryable() bool }); ok {
			return r.Retryable()
		}
	case KindGraph:
		if e.Detail == DetailSubmissionFailed {
			return true
		}
		var ge *graph.Error
		return e.Detail == "" && errors.As(e.Err, &ge) && ge.Retryable()
	case KindJMAP:
		return jmapRetryable(e.Err)
	}
	return true
}

// asksToWait is whether the server asked to come back later, which is what a throttle (Graph's 429
// or 503) and an IMAP NO [UNAVAILABLE] say by contract: what it was asked is tried again, and
// nothing more is asked of it now. A 5xx or a SERVERBUG is an ordinary failure, which may last.
func asksToWait(err error) bool {
	var se *SyncError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Kind {
	case KindGraph:
		return errors.Is(se.Err, graph.ErrThrottled)
	case KindJMAP:
		var h *jmap.HTTPError
		return errors.As(se.Err, &h) && (h.Status == 429 || h.Status == 503)
	case KindIMAP:
		var ie *imap.Error
		return errors.As(se.Err, &ie) && ie.Kind == imap.KindUnavailable && ie.Code == "UNAVAILABLE"
	}
	return false
}

// breaksConnection is whether the IMAP connection is gone and has to be opened again, or Graph
// cannot be reached: either way the next folder would fail the same.
func (e *SyncError) breaksConnection() bool {
	if e.Kind == KindGraph {
		return errors.Is(e.Err, graph.ErrNet)
	}
	if e.Kind == KindJMAP {
		return errors.Is(e.Err, jmap.ErrTransport) || errors.Is(e.Err, jmap.ErrTimeout)
	}
	if e.Kind != KindIMAP {
		return false
	}
	return errors.Is(e.Err, imap.ErrNet) || errors.Is(e.Err, imap.ErrProtocolViolation)
}

func imapCode(err error) string {
	var ie *imap.Error
	if !errors.As(err, &ie) {
		return "protocol_violation"
	}
	switch ie.Kind {
	case imap.KindNet:
		switch {
		case errors.Is(ie.Net, lineconn.ErrTimeout):
			return "net.timeout"
		case errors.Is(ie.Net, lineconn.ErrClosed):
			return "net.closed"
		}
		return "net.io"
	case imap.KindStartTLSNotOffered:
		return "starttls_not_offered"
	case imap.KindAuthenticationFailed:
		return "authentication_failed"
	case imap.KindNo:
		return "no"
	case imap.KindUnavailable:
		return "unavailable"
	case imap.KindBad:
		return "bad"
	case imap.KindExtensionMissing:
		return "extension_missing"
	case imap.KindFolderMissing:
		return "folder_missing"
	case imap.KindCancelled:
		return "cancelled"
	}
	return "protocol_violation"
}

func smtpCode(err error) string {
	var se *smtp.Error
	if !errors.As(err, &se) {
		return "malformed_reply"
	}
	name := map[smtp.Kind]string{
		smtp.KindNet: "net", smtp.KindStartTLSNotOffered: "starttls_not_offered",
		smtp.KindAuthenticationFailed: "authentication_failed", smtp.KindXOAuth2NotOffered: "xoauth2_not_offered",
		smtp.KindRejected: "rejected", smtp.KindSessionRefused: "session_refused",
		smtp.KindRecipientRejected: "recipient_rejected", smtp.KindNoRecipients: "no_recipients",
		smtp.KindInvalidRecipient: "invalid_recipient", smtp.KindSMTPUTF8NotOffered: "smtputf8_not_offered",
	}[se.Kind]
	if name == "" {
		name = "unknown"
	}
	if se.Code > 0 {
		name += "." + strconv.Itoa(se.Code)
	}
	return name
}

// graphCodes are Graph failures' names in a code.
var graphCodes = map[graph.Kind]string{
	graph.KindNet: "net", graph.KindToken: "net", graph.KindUnauthorized: "unauthorized", graph.KindNotFound: "not_found",
	graph.KindForbidden: "forbidden", graph.KindConflict: "conflict", graph.KindPreconditionFailed: "precondition_failed",
	graph.KindThrottled: "throttled", graph.KindStatus: "status", graph.KindMalformed: "malformed",
	graph.KindTooLarge: "too_large", graph.KindOffHost: "off_host", graph.KindPlainRefused: "plain_refused",
	graph.KindLoop: "loop", graph.KindDeltaExpired: "delta_expired", graph.KindTooLargeForMIME: "too_large_for_mime",
}

// graphCode is a Graph failure's name: "throttled", "status.503". Graph's own error code is not
// in it.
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

// graphErr is a Graph mail call's error as a SyncError: a sign-in that is gone is KindNeedsSignIn,
// a ctx that ended KindCancelled, a token that could not be renewed otherwise the network, and
// anything else Graph's failure as it is (a 401 after the one renewal reads as sign-in again).
func graphErr(err error) error {
	if err == nil {
		return nil
	}
	var se *SyncError
	if errors.As(err, &se) {
		return se
	}
	switch {
	case errors.Is(err, accounts.ErrNeedsSignIn):
		return &SyncError{Kind: KindNeedsSignIn, Err: err}
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	var ge *graph.Error
	if !errors.As(err, &ge) || ge.Kind == graph.KindToken {
		return &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNet}}
	}
	return &SyncError{Kind: KindGraph, Err: ge}
}

// imapErr is an IMAP call's error as a SyncError; a ctx that ended is KindCancelled.
func imapErr(err error) error {
	if err == nil {
		return nil
	}
	var se *SyncError
	if errors.As(err, &se) {
		return se
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, imap.ErrCancelled) {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	var ie *imap.Error
	if !errors.As(err, &ie) {
		err = imap.ErrProtocolViolation
	}
	return &SyncError{Kind: KindIMAP, Err: err}
}

// smtpErr is a submission's error as a SyncError.
func smtpErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	return &SyncError{Kind: KindSMTP, Err: err}
}

// storeErr is a store call's error as a SyncError.
func storeErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNoSuchFolder):
		return &SyncError{Kind: KindStore, Detail: DetailNoSuchFolder, Err: err}
	case errors.Is(err, store.ErrNoSuchMessage):
		return &SyncError{Kind: KindStore, Detail: DetailNoSuchMessage, Err: err}
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	return &SyncError{Kind: KindStore, Err: err}
}

// credentialErr is why the account has no credential, as a SyncError.
func credentialErr(err error) error {
	switch {
	case errors.Is(err, accounts.ErrNoPassword):
		return &SyncError{Kind: KindNoPassword}
	case errors.Is(err, accounts.ErrNeedsSignIn):
		return &SyncError{Kind: KindNeedsSignIn}
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	return &SyncError{Kind: KindSecrets}
}

// asSync is any error as a SyncError, for its code.
func asSync(err error) *SyncError {
	var se *SyncError
	if errors.As(err, &se) {
		return se
	}
	return &SyncError{Kind: KindStore, Err: err}
}

// jmapCode is a JMAP failure's name: "net", "status.503", "method.forbidden". The server's words
// are not in it.
func jmapCode(err error) string {
	var h *jmap.HTTPError
	var m *jmap.MethodError
	switch {
	case errors.Is(err, jmap.ErrAuth):
		return "auth"
	case errors.Is(err, jmap.ErrTransport):
		return "net"
	case errors.Is(err, jmap.ErrTimeout):
		return "net.timeout"
	case errors.Is(err, jmap.ErrNotFound):
		return "not_found"
	case errors.Is(err, jmap.ErrTooLarge):
		return "too_large"
	case errors.Is(err, jmap.ErrCannotCalculate):
		return "cannot_calculate_changes"
	case errors.Is(err, jmap.ErrRefused):
		return "refused"
	case errors.As(err, &h):
		return "status." + strconv.Itoa(h.Status)
	case errors.As(err, &m) && m.Type != "":
		return "method." + m.Type
	}
	return "malformed"
}

// jmapRetryable is whether a JMAP failure may mend by itself: the network, a timeout, a server
// error or a throttle; never a refused sign-in or an answer that does not read.
func jmapRetryable(err error) bool {
	var h *jmap.HTTPError
	switch {
	case errors.Is(err, jmap.ErrTransport), errors.Is(err, jmap.ErrTimeout):
		return true
	case errors.As(err, &h):
		return h.Status >= 500 || h.Status == 429 || h.Status == 408
	}
	var m *jmap.MethodError
	return errors.As(err, &m) && (m.Type == "serverUnavailable" || m.Type == "serverFail" || m.Type == "stateMismatch")
}

// jmapErr is a JMAP mail call's error as a SyncError: a ctx that ended is KindCancelled, a
// credential missing what credentialErr says, anything else JMAP's failure as it is.
func jmapErr(err error) error {
	if err == nil {
		return nil
	}
	var se *SyncError
	if errors.As(err, &se) {
		return se
	}
	switch {
	case errors.Is(err, jmap.ErrCancelled), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	case errors.Is(err, accounts.ErrNoPassword), errors.Is(err, accounts.ErrNeedsSignIn):
		return credentialErr(err)
	}
	return &SyncError{Kind: KindJMAP, Err: err}
}
