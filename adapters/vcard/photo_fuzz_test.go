// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package vcard

import (
	"testing"
)

func FuzzSafePhoto(f *testing.F) {
	for _, b := range photoSeeds() {
		f.Add(b)
	}
	f.Fuzz(checkPhoto)
}
