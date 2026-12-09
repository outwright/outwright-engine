// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package push

import (
	"testing"
)

// Any registry handed over, however out of shape, is kept or passed over, never a panic or an
// error: only a failing store is one.
func FuzzImportRegistry(f *testing.F) {
	importRegistrySeeds(f, func(raw []byte) { f.Add(raw) })
	f.Fuzz(checkImportRegistry)
}
