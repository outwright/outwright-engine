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

// Any Email/import answer reads without a panic, as an id within its cap or an error.
func FuzzImportInState(f *testing.F) {
	importSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkImportInState)
}

// Any Email/query answer reads without a panic, with only valid ids, no more than are listed, and
// a position, limit and total in range.
func FuzzReadQuery(f *testing.F) {
	f.Add([]byte(`{"ids":["a","b"],"position":0,"limit":2,"total":5}`))
	f.Add([]byte(`{"ids":["","a b"],"position":-1,"limit":-1,"total":-1}`))
	f.Add([]byte(`{"ids":null}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		page, err := readQuery(raw)
		if err != nil {
			return
		}
		if len(page.ids) > maxListed || page.position < 0 || page.limit < 0 || page.total < -1 {
			t.Fatalf("out of range: %d ids, position %d, limit %d, total %d", len(page.ids), page.position, page.limit, page.total)
		}
		for _, id := range page.ids {
			if !validID(id) {
				t.Fatalf("an id that is none: %q", id)
			}
		}
		page.more(len(page.ids))
	})
}
