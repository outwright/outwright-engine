// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"testing"
)

func FuzzParseMessageID(f *testing.F) {
	parseMessageIDSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkParseMessageID)
}
