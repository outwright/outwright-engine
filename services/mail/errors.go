// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/failure"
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
	// KindActionAbandoned is a queued change to a message given up and undone: the server refused
	// it for good or kept refusing it, or its message was never found there.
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
	// KindSignInServer is the sign-in server an OAuth token is renewed at, reached unsafely (its
	// certificate does not verify) or not there (its name does not exist): Err is the
	// *oauth.Error. The owner's to settle, as a mail server's own would be.
	KindSignInServer
)

// Store details: what of the store could not be used.
const (
	DetailNoSuchFolder    = "no_such_folder"
	DetailNoSuchMessage   = "no_such_message"
	DetailNotOnServer     = "not_on_server"
	DetailDraftUnreadable = "draft_unreadable"
	// DetailBodyLost: a body fetched to be read was let go of again before it could be.
	DetailBodyLost = "body_lost"
	// DetailBlockedSendersFull: the account blocks store.MaxBlockedSenders already.
	DetailBlockedSendersFull = "blocked_senders_full"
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
	// Unrepeatable is a call that failed that is not safe to send again as it was (an import): a
	// 503 to it may come after the server took it, so it is no ask to wait (asksToWait).
	Unrepeatable bool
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
	// ErrBlockedSendersFull: the account blocks as many senders as it keeps.
	ErrBlockedSendersFull = &SyncError{Kind: KindStore, Detail: DetailBlockedSendersFull}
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
		if errors.Is(e.Err, accounts.ErrNoPasswordYet) {
			return "no_password_yet"
		}
		return "no_password"
	case KindNeedsSignIn:
		if errors.Is(e.Err, accounts.ErrNeverSignedIn) {
			return "never_signed_in"
		}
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
		return "graph." + failure.GraphCode(e.Err)
	case KindJMAP:
		return "jmap." + jmapCode(e.Err)
	case KindSignInServer:
		if errors.Is(e.Err, oauth.ErrUnknownHost) {
			return "oauth.unknown_host"
		}
		return "oauth.certificate"
	}
	return "unknown"
}

// protocols name the protocol of each kind of failure that has one, for the log.
var protocols = map[ErrorKind]string{KindIMAP: "imap", KindSMTP: "smtp", KindGraph: "graph", KindJMAP: "jmap", KindDAV: "dav",
	KindSignInServer: "oauth"}

// logged is the failure's attributes for a log line: its area, protocol, the command the server
// refused (its verb) and code, Graph's own error code when it has one (a code of Graph's, never
// its text), and what lies under a failure of the store (cause).
func (e *SyncError) logged() []any {
	attrs := []any{"area", cmp.Or(e.Area, AreaMail)}
	if p := protocols[e.Kind]; p != "" {
		attrs = append(attrs, "protocol", p)
	}
	var ie *imap.Error
	var sm *smtp.Error
	switch {
	case errors.As(e.Err, &ie) && ie.Command != "":
		attrs = append(attrs, "command", ie.Command)
	case errors.As(e.Err, &sm) && sm.Command != "":
		attrs = append(attrs, "command", sm.Command)
	}
	attrs = append(attrs, "code", e.Code())
	var ge *graph.Error
	if errors.As(e.Err, &ge) && ge.Code != "" {
		attrs = append(attrs, "graph_code", ge.Code)
	}
	if c := causeOf(e); c != "" {
		attrs = append(attrs, "cause", c)
	}
	return attrs
}

// OwnClass is the class mail's own kinds settle (failure.Owned): no password or a sign-in gone
// wait for the owner to sign in; a change given up is the owner's to settle; a folder change
// refused for good, something held here that cannot be used, and a message Graph refuses to carry
// are refused for good; an organization blocking Graph mail is the owner's to settle; the keychain
// and a sync cut short are passing. A protocol's failure is its error's to settle.
func (e *SyncError) OwnClass() (model.FailureClass, bool) {
	switch e.Kind {
	case KindNoPassword, KindNeedsSignIn:
		return model.FailureSignIn, true
	case KindSignInServer:
		// A sign-in server's name that does not exist is the network's, as an IMAP server's is.
		if errors.Is(e.Err, oauth.ErrUnknownHost) {
			return model.FailurePassing, true
		}
		return model.FailureOwner, true
	case KindActionAbandoned:
		return model.FailureOwner, true
	case KindFolderChangeRefused:
		return model.FailureRefused, true
	case KindSecrets, KindCancelled:
		return model.FailurePassing, true
	case KindStore:
		if e.Detail != "" {
			return model.FailureRefused, true
		}
	case KindGraph:
		switch {
		case e.Detail == DetailMailBlocked:
			return model.FailureOwner, true
		case e.Detail == DetailSubmissionFailed:
			return model.FailurePassing, true
		case graphSendRefusals[e.Detail]:
			return model.FailureRefused, true
		}
	}
	return model.FailureNone, false
}

// asksToWait is whether the server asked to come back later (failure.AsksToWait): what it was asked
// is tried again, and nothing more is asked of it now. A 503 to a call not safe to repeat
// (Unrepeatable) is no such ask.
func asksToWait(err error) bool {
	var se *SyncError
	if !errors.As(err, &se) {
		return false
	}
	return failure.AsksToWait(se, !se.Unrepeatable)
}

// breaksConnection is whether the IMAP connection is gone and has to be opened again, or Graph,
// JMAP or the sign-in server cannot be reached (safely): either way the next folder would fail the
// same.
func (e *SyncError) breaksConnection() bool {
	if e.Kind == KindGraph {
		return errors.Is(e.Err, graph.ErrNet) || errors.Is(e.Err, graph.ErrCertificate) || errors.Is(e.Err, graph.ErrUnknownHost)
	}
	if e.Kind == KindJMAP {
		return errors.Is(e.Err, jmap.ErrTransport) || errors.Is(e.Err, jmap.ErrTimeout) ||
			errors.Is(e.Err, jmap.ErrCertificate) || errors.Is(e.Err, jmap.ErrUnknownHost)
	}
	if e.Kind == KindSignInServer {
		return true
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
		return withPart("no", ie.Code)
	case imap.KindUnavailable:
		return withPart("unavailable", ie.Code)
	case imap.KindBad:
		return "bad"
	case imap.KindExtensionMissing:
		return "extension_missing"
	case imap.KindFolderMissing:
		return "folder_missing"
	case imap.KindCancelled:
		return "cancelled"
	case imap.KindCertificate:
		return "certificate"
	case imap.KindUnknownHost:
		return "unknown_host"
	case imap.KindDataBeforeTLS:
		return "data_before_tls"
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
		smtp.KindEncryptionRequired: "encryption_required", smtp.KindCertificate: "certificate",
		smtp.KindUnknownHost: "unknown_host", smtp.KindDataBeforeTLS: "data_before_tls", smtp.KindAuthSetup: "auth_setup",
	}[se.Kind]
	if name == "" {
		name = "unknown"
	}
	if se.Code > 0 {
		name += "." + strconv.Itoa(se.Code)
		name = withPart(name, se.Status)
	}
	return name
}

// maxPart bounds a part withPart adds to a code.
const maxPart = 40

// withPart is code with part (a server's response code, an enhanced status, a problem type, a
// condition) after it, in lower case, when part is made of letters, digits, '-', '_' and '.' and
// at most maxPart long; code alone otherwise.
func withPart(code, part string) string {
	if part == "" || len(part) > maxPart {
		return code
	}
	part = strings.ToLower(part)
	for _, r := range part {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.' {
			return code
		}
	}
	return code + "." + part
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
	if se := signInServerErr(err); se != nil {
		return se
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
	case errors.Is(err, store.ErrAccountOff):
		// Turned off on this device, the account is none here: nothing is queued for it.
		return ErrNoSuchAccount
	case errors.Is(err, store.ErrBlockedSendersFull):
		return &SyncError{Kind: KindStore, Detail: DetailBlockedSendersFull, Err: err}
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	return &SyncError{Kind: KindStore, Err: err}
}

// credentialErr is why the account has no credential, as a SyncError.
func credentialErr(err error) error {
	if se := signInServerErr(err); se != nil {
		return se
	}
	switch {
	case errors.Is(err, accounts.ErrNoPassword):
		return &SyncError{Kind: KindNoPassword, Err: err}
	case errors.Is(err, accounts.ErrNeedsSignIn):
		return &SyncError{Kind: KindNeedsSignIn, Err: err}
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	return &SyncError{Kind: KindSecrets}
}

// signInServerErr is KindSignInServer when err is a renewal that failed on a sign-in server whose
// certificate does not verify or whose name does not exist; nil for anything else.
func signInServerErr(err error) *SyncError {
	if errors.Is(err, oauth.ErrCertificate) || errors.Is(err, oauth.ErrUnknownHost) {
		return &SyncError{Kind: KindSignInServer, Err: err}
	}
	return nil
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
	case errors.Is(err, jmap.ErrCertificate):
		return "certificate"
	case errors.Is(err, jmap.ErrUnknownHost):
		return "unknown_host"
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
		return withPart("status."+strconv.Itoa(h.Status), h.Problem)
	case errors.As(err, &m) && m.Type != "":
		return "method." + m.Type
	}
	return "malformed"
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
