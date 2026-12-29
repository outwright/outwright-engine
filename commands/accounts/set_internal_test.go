// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"errors"
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

// A change that found the account's servers or user name changed by something else meanwhile has a
// code of its own, so a client can tell it from a change that could not be made.
func TestAChangeFoundChangedMeanwhileHasACodeOfItsOwn(t *testing.T) {
	err := updateErr(fmt.Errorf("wrapped: %w", accountservice.ErrChangedMeanwhile))
	var fail *commands.Failure
	if !errors.As(err, &fail) || fail.Code != CodeChangedMeanwhile {
		t.Errorf("got %v", err)
	}
}

// A switch back to a password that a JMAP, calendars' or contacts' server refused is the sign-in
// refused, and one that server could not be reached for is a server failure, as for IMAP and SMTP.
func TestAPasswordRefusedByAnotherServerIsASignInRefused(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{&accountservice.PasswordRefusedError{Server: accountservice.SideCalendars, Err: errors.New("401")}, protocol.CodeSignInNeeded},
		{&accountservice.PasswordRefusedError{Server: accountservice.ServerJMAP,
			Err: fmt.Errorf("%w: down", accountservice.ErrServerUnreachable)}, protocol.CodeServerFailed},
	} {
		var fail *commands.Failure
		if err := updateErr(c.err); !errors.As(err, &fail) || fail.Code != c.code {
			t.Errorf("%v: got %v", c.err, err)
		}
	}
}
