// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"
)

// FuzzShownPath: a folder path from the server, however it is made, is shown without a panic.
func FuzzShownPath(f *testing.F) {
	shownPathSeeds(f, func(path string, delimiter string) { f.Add(path, delimiter) })
	f.Fuzz(checkShownPath)
}
