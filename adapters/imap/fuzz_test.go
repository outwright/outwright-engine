// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package imap

import "testing"

// The fuzz targets read server answers from arbitrary bytes; the checks and the seeds are in
// answers_test.go, where the seeds also run as unit tests.

func FuzzReadResponse(f *testing.F) {
	for _, s := range trickyResponses {
		f.Add([]byte(s))
	}
	f.Fuzz(checkReadResponse)
}

func FuzzDecodeUTF7(f *testing.F) {
	for _, s := range trickyUTF7 {
		f.Add(s)
	}
	f.Fuzz(checkUTF7)
}

// FuzzMetadataAndID reads METADATA (RFC 5464) and ID (RFC 2971) answers from arbitrary bytes.
func FuzzMetadataAndID(f *testing.F) {
	for _, s := range trickyMetadataAndID {
		f.Add([]byte(s))
	}
	f.Fuzz(checkMetadataAndID)
}

// FuzzStructure reads a BODYSTRUCTURE: its parts and its calendar parts within their caps.
func FuzzStructure(f *testing.F) {
	for _, s := range trickyStructures {
		f.Add([]byte(s))
	}
	f.Fuzz(checkStructure)
}

func FuzzFetchBodies(f *testing.F) {
	for _, s := range trickyBodies {
		f.Add([]byte(s))
	}
	f.Fuzz(checkFetchBodies)
}

func FuzzNotifyAnswer(f *testing.F) {
	for _, s := range trickyNotifications {
		f.Add([]byte(s))
	}
	f.Fuzz(checkNotifyAnswer)
}

func FuzzESearch(f *testing.F) {
	for _, c := range trickyESearches {
		f.Add([]byte(c[0]), c[1])
	}
	f.Fuzz(checkESearch)
}

// FuzzReadUntilClosed reads whatever a server sends after LOGOUT's answer, until it closes.
func FuzzReadUntilClosed(f *testing.F) {
	for _, s := range trickyAfterLogout {
		f.Add([]byte(s))
	}
	f.Fuzz(checkReadUntilClosed)
}
