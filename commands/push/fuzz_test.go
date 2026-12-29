// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package push

import (
	"testing"
)

// Any token and any address to join is taken or refused with a code, never a panic.
func FuzzPushParams(f *testing.F) {
	pushParamsSeeds(f, func(token string, join string) { f.Add(token, join) })
	f.Fuzz(checkPushParams)
}

// Any value of push.included is refused or taken as yes or no, never a panic, and the service is
// told what the answer says.
func FuzzPushIncluded(f *testing.F) {
	pushIncludedSeeds(f, func(value string) { f.Add(value) })
	f.Fuzz(checkPushIncluded)
}

// Any value of a switch's wait is refused or taken as yes or no, never a panic: no keeps the
// owner's wish and answers at once, yes switches as before.
func FuzzPushWait(f *testing.F) {
	pushWaitSeeds(f, func(command, value string) { f.Add(command, value) })
	f.Fuzz(checkPushWait)
}
