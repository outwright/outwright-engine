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
