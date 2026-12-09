// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package vcard

import (
	"testing"
)

func FuzzRead(f *testing.F) {
	for _, fixture := range vcardFixtures() {
		f.Add(fixture)
	}
	f.Add(vcf("3.0", "item1.TEL;CELL;PREF:+4670", "item1.X-ABLabel:Mobil", "PHOTO;ENCODING=b;TYPE=PNG:iVBORw0KGgo="))
	f.Fuzz(func(t *testing.T, data []byte) { checkCards(t, data) })
}
