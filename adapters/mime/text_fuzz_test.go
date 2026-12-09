// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"testing"
)

func FuzzText(f *testing.F) {
	for _, s := range trickyTextHTML {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, html string) { _ = Text(html); _ = previewText(html) })
}
