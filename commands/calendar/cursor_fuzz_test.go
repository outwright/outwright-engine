// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package calendar

import (
	"testing"
)

// A cursor of calendar.events is the client's text: it resolves within its bounds or is refused.
func FuzzEventsCursor(f *testing.F) {
	eventsCursorSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkEventsCursor)
}
