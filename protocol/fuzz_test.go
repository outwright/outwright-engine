// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package protocol

import (
	"testing"
)

func FuzzDecode(f *testing.F) {
	decodeSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkDecode)
}
