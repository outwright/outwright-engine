// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"testing"
)

// Any text is read without a panic, and what is taken is kept as valid UTF-8 holding none of the
// hidden characters, read again as itself.
func FuzzPictureSender(f *testing.F) {
	pictureSenderSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkPictureSender)
}
