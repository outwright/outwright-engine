// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"
)

func FuzzParseQuery(f *testing.F) {
	parseQuerySeeds(f, func(s string) { f.Add(s) })
	f.Fuzz(checkParseQuery)
}
