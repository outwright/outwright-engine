// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package files

import (
	"testing"
)

// Whatever a sender calls a file, its name is one file in the folder it is saved in: no folder, no
// hidden file, no dot or space at its end, and short enough for any file system.
func FuzzName(f *testing.F) {
	nameSeeds(f, func(name string) { f.Add(name) })
	f.Fuzz(checkName)
}
