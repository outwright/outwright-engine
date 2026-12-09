// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"testing"
)

func FuzzWithoutPadding(f *testing.F) {
	for _, s := range paddedTexts {
		f.Add(s)
	}
	f.Fuzz(checkWithoutPadding)
}

func FuzzPreviewOfServerText(f *testing.F) {
	f.Add(trickyServerText, 5)
	f.Fuzz(checkPreviewOfServerText)
}
