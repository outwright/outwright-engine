// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"
)

// FuzzReservedFolders: a server's folder paths and names, however they are made, are read for
// reserved folders without a panic, and a reserved folder at the top is never listed.
func FuzzReservedFolders(f *testing.F) {
	reservedSeeds(f, func(path, prefix, delimiter, name, parent string) { f.Add(path, prefix, delimiter, name, parent) })
	f.Fuzz(checkReserved)
}
