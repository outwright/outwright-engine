// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package deflate

import (
	"testing"
)

// Bytes that are not DEFLATE fail the read, never panic.
func FuzzRead(f *testing.F) {
	readSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkRead)
}
