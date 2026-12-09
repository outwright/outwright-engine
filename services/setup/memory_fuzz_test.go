// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package setup

import (
	"testing"
)

func FuzzMemory(f *testing.F) {
	memorySeeds(f, func(held []byte) { f.Add(held) })
	f.Fuzz(checkMemory)
}
