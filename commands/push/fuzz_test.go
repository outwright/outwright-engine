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
