// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package setup

import (
	"testing"
)

func FuzzPackets(f *testing.F) {
	packetsSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkPackets)
}

func FuzzSymmetricOpen(f *testing.F) {
	symmetricOpenSeeds(f, func(message []byte) { f.Add(message) })
	f.Fuzz(checkSymmetricOpen)
}

func FuzzParsePairingCode(f *testing.F) {
	parsePairingCodeSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkParsePairingCode)
}

func FuzzParsePassphrase(f *testing.F) {
	parsePassphraseSeeds(f, func(typed string) { f.Add(typed) })
	f.Fuzz(checkParsePassphrase)
}

func FuzzDecodeBundle(f *testing.F) {
	decodeBundleSeeds(f, func(doc []byte) { f.Add(doc) })
	f.Fuzz(checkDecodeBundle)
}

// FuzzRecords hands a receiving channel messages that open, holding arbitrary records.
func FuzzRecords(f *testing.F) {
	recordsSeeds(f, func(split byte, data []byte, which byte) { f.Add(split, data, which) })
	f.Fuzz(checkRecords)
}
