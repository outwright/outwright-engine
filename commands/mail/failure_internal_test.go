// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// Graph's mail failing while a command waits on it (a message's text, older mail) is the mail
// server failing, its code in the detail, as IMAP's is.
func TestAGraphFailureIsTheMailServerFailing(t *testing.T) {
	for _, se := range []*mailservice.SyncError{
		{Kind: mailservice.KindGraph},
		{Kind: mailservice.KindGraph, Detail: mailservice.DetailMaybeSent},
		mailservice.ErrMailBlocked,
	} {
		var f *commands.Failure
		if !errors.As(failure(se), &f) || f.Code != protocol.CodeServerFailed {
			t.Fatalf("%s: %v", se.Code(), failure(se))
		}
		var d struct{ Detail string }
		if json.Unmarshal(f.Payload, &d) != nil || d.Detail != se.Code() {
			t.Fatalf("%s: detail %s", se.Code(), f.Payload)
		}
	}
}

// A body let go of again while it was read is the server's failure to give it for now: try again.
func TestABodyLostIsAFailureToTryAgain(t *testing.T) {
	var f *commands.Failure
	if !errors.As(failure(mailservice.ErrBodyLost), &f) || f.Code != protocol.CodeServerFailed {
		t.Fatalf("%v", failure(mailservice.ErrBodyLost))
	}
}
