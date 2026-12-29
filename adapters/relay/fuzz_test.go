// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package relay

import (
	"testing"
)

// Any answer the relay gives, under any status, is read without a panic, and a subscription read
// from one pushes to https or loopback alone.
func FuzzRelayAnswers(f *testing.F) {
	check := relayAnswersRig(f, func(s int, ra string, b []byte) { f.Add(s, ra, b) })
	f.Fuzz(check)
}
