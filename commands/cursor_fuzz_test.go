// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package commands

import (
	"testing"
)

func FuzzDecodeCursor(f *testing.F) {
	decodeCursorSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkDecodeCursor)
}
