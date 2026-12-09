// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package lineconn

import (
	"testing"
)

func FuzzReadLine(f *testing.F) {
	readLineSeeds(f, func(data []byte, max int) { f.Add(data, max) })
	f.Fuzz(checkReadLine)
}
