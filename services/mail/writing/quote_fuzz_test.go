// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package writing

import (
	"testing"
)

func FuzzClean(f *testing.F) {
	cleanSeeds(f, func(html string) { f.Add(html) })
	f.Fuzz(checkClean)
}
