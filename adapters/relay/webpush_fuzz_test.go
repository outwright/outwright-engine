// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package relay

import (
	"testing"
)

func FuzzDecrypt(f *testing.F) {
	check := decryptRig(f, func(body []byte) { f.Add(body) })
	f.Fuzz(check)
}
