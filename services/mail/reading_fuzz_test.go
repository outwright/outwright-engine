// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"
)

// FuzzPrefix: a prefix of a message's HTML, however it is made, is cut within its bound.
func FuzzPrefix(f *testing.F) {
	prefixSeeds(f, func(html string, n int) { f.Add(html, n) })
	f.Fuzz(checkPrefix)
}
