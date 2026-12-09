// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package relay

import (
	"testing"
)

func FuzzRelayBody(f *testing.F) {
	relayBodySeeds(f, func(body []byte) { f.Add(body) })
	f.Fuzz(checkRelayBody)
}
