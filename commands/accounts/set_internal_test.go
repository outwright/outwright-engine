// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"errors"
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/commands"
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
