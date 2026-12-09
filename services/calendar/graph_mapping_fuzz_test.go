// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package calendar

import (
	"testing"
)

// FuzzGraphEvent reads any bytes as a Graph event, lays it out and writes it back without a trap.
func FuzzGraphEvent(f *testing.F) {
	graphEventSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkGraphEventAndUID)
}
