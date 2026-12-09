// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"testing"
)

func FuzzHeaderBlock(f *testing.F) {
	f.Add(fixtureAlternative, 1000)
	f.Add([]byte(trickyHeaderBlock), 3)
	f.Fuzz(checkHeaderBlock)
}

func FuzzEncodedWords(f *testing.F) {
	for _, s := range trickyEncodedWords {
		f.Add(s)
	}
	f.Fuzz(checkEncodedWords)
}

func FuzzStructuredField(f *testing.F) {
	f.Add(trickyStructuredField)
	f.Fuzz(func(t *testing.T, s string) { StructuredField(s) })
}

func FuzzAddressList(f *testing.F) {
	for _, s := range trickyAddressLists {
		f.Add(s)
	}
	f.Fuzz(checkAddressList)
}

func FuzzDate(f *testing.F) {
	for _, s := range trickyDates {
		f.Add(s)
	}
	f.Fuzz(checkDate)
}
