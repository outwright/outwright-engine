// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package push

import (
	"testing"
)

// Any payload is read without a panic: a known subscription's or none.
func FuzzReceivedPayload(f *testing.F) {
	check := receivedPayloadRig(f, func(payload []byte) { f.Add(payload) })
	f.Fuzz(check)
}
