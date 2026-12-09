// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"testing"
)

// FuzzExpand reads a rule and lays a series with it out over a window: never a failure, never
// more than the cap, always in order and inside the window.
func FuzzExpand(f *testing.F) {
	expandSeeds(f, func(text string, startSeed int64, windowDays uint16, kind uint8) {
		f.Add(text, startSeed, windowDays, kind)
	})
	f.Fuzz(checkExpand)
}
