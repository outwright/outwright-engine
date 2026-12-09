// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package contacts

import (
	"testing"
)

// A cursor of contacts.list is the client's text: any of it resolves or is refused, never more.
func FuzzListCursor(f *testing.F) {
	listCursorSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkListCursor)
}

// The lists contacts.save takes are the client's text: read or refused, within their bounds.
func FuzzSavedLists(f *testing.F) {
	savedListsSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkSavedLists)
}
