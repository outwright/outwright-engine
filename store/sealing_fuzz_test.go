// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package store

import (
	"testing"
)

// Whatever bytes the encrypted columns hold, reading never fails or panics.
func FuzzScanSealedValues(f *testing.F) {
	scanSealedValuesSeeds(f, func(subject []byte, preview []byte) { f.Add(subject, preview) })
	f.Fuzz(checkScanSealedValues)
}
