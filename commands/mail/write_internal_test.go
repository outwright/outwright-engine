// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// A failure of mail.write carries a code of the protocol, never the mail service's own.
func TestAWriteFailureCarriesAProtocolCode(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{&mailservice.SyncError{Kind: mailservice.KindIMAP}, protocol.CodeServerFailed},
		{&mailservice.SyncError{Kind: mailservice.KindSMTP}, protocol.CodeServerFailed},
		{mailservice.ErrNeedsSignIn, protocol.CodeSignInNeeded},
		{mailservice.ErrNoPassword, protocol.CodeSignInNeeded},
		// A store's failure is the command's own (<name>_failed), which a code-less error becomes.
		{&mailservice.SyncError{Kind: mailservice.KindStore, Detail: "draft_unreadable"}, ""},
	}
	for _, c := range cases {
		err := writeErr(c.err)
		var f *commands.Failure
		got := ""
		if errors.As(err, &f) {
			got = f.Code
		}
		if got != c.code || strings.Contains(got, ".") {
			t.Errorf("%v: code %q, want %q", c.err, got, c.code)
		}
	}
}
