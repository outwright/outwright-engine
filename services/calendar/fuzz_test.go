// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package calendar

import (
	"testing"
)

// FuzzMapping reads any calendar object, and writes every kind of edit into it, without a trap.
func FuzzMapping(f *testing.F) {
	mappingSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkMapping)
}
