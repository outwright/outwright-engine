// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package graph

import (
	"testing"
)

func FuzzMeAddresses(f *testing.F) {
	meAddressesSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkMeAddresses)
}
