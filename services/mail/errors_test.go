// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
)

// ErrorCodeTests: a code names the failure from the outermost case to the innermost, keeps a
// status number, and drops whatever a server or a message put in it.
func TestAnErrorsCodeNamesItsCases(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  *SyncError
		code string
	}{
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: lineconn.ErrTimeout}}, "imap.net.timeout"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: errors.New("x")}}, "imap.net.io"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "a@b.example secret"}}, "imap.no"},
		{&SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed}, "imap.authentication_failed"},
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRejected, Code: 550, Text: "no such user bo@example.org"}}, "smtp.rejected.550"},
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550, Recipient: "bo@example.org"}}, "smtp.recipient_rejected.550"},
		{ErrNoPassword, "no_password"},
		{ErrNoSuchFolder, "store.no_such_folder"},
		{ErrActionAbandoned, "action_abandoned"},
	} {
		if got := c.err.Code(); got != c.code {
			t.Errorf("%s: code %q", c.code, got)
		}
		if msg := c.err.Error(); strings.Contains(msg, "example") || strings.Contains(msg, "secret") {
			t.Errorf("%s: %q carries server text", c.code, msg)
		}
	}
}

func TestAnErrorSaysWhetherAnotherTryIsWorthMaking(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err   *SyncError
		retry bool
	}{
		{&SyncError{Kind: KindIMAP, Err: imap.ErrNet}, true},
		{&SyncError{Kind: KindIMAP, Err: imap.ErrNo}, true},
		{&SyncError{Kind: KindIMAP, Err: imap.ErrBad}, false},
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 450}}, true},
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550}}, false},
		{ErrNoPassword, false},
		{ErrActionAbandoned, false},
		{&SyncError{Kind: KindStore}, true},
		{&SyncError{Kind: KindStore, Detail: DetailDraftUnreadable}, false},
	} {
		if got := c.err.Retryable(); got != c.retry {
			t.Errorf("%s: retryable %v", c.err.Code(), got)
		}
	}
}

func TestAnErrorMatchesItsKindAndItsProtocolsError(t *testing.T) {
	t.Parallel()
	err := error(&SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed})
	if !errors.Is(err, imap.ErrAuthenticationFailed) || errors.Is(err, ErrNoPassword) {
		t.Error("matched wrongly")
	}
	if !errors.Is(&SyncError{Kind: KindStore, Detail: DetailNoSuchFolder}, ErrNoSuchFolder) ||
		errors.Is(&SyncError{Kind: KindStore, Detail: DetailNoSuchMessage}, ErrNoSuchFolder) {
		t.Error("store details matched wrongly")
	}
}
