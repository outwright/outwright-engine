// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"testing"
)

// Any headers are read without a panic, and nothing is vouched that the plain reading would not
// vouch for: the topmost verdict of the owner's id by its first token, dmarc=pass in its dmarc
// result, for a value that is a domain.
func FuzzDMARCVouched(f *testing.F) {
	dmarcVouchedSeeds(f, func(first string, second string, name string, order uint8) { f.Add(first, second, name, order) })
	f.Fuzz(checkDMARCVouched)
}
