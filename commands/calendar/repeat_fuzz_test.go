// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package calendar

import (
	"testing"
)

// Any text read as a repeat never panics, and a rule it gives is one an RRULE reader reads back.
func FuzzReadRepeat(f *testing.F) {
	readRepeatSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkReadRepeat)
}
