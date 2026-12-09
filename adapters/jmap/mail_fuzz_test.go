// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package jmap

import (
	"testing"
)

// Any session body reads without a panic, and what reads has every limit within its bounds and
// only URLs on the server's own host.
func FuzzSession(f *testing.F) {
	check := sessionRig(f, func(b []byte) { f.Add(b) })
	f.Fuzz(check)
}

// Any Email/get answer reads without a panic, and every email read has a valid id and values
// within their caps.
func FuzzEmailGet(f *testing.F) {
	emailGetSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkEmailGet)
}

// Any stream reads without a panic, each event within its cap, and a state event's changes read.
func FuzzEventSource(f *testing.F) {
	eventSourceSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkEventSource)
}
