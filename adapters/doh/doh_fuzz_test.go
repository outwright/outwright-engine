// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package doh

import (
	"testing"
)

// FuzzParseDoHAnswer holds that no answer, however hostile, makes the reader panic, and that
// what it returns is bounded.
func FuzzParseDoHAnswer(f *testing.F) {
	parseDoHAnswerSeeds(f, func(data []byte) { f.Add(data) })
	f.Fuzz(checkParseDoHAnswer)
}
