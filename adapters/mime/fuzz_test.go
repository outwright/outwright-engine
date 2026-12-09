// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"testing"
)

func FuzzParse(f *testing.F) {
	parseSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkParse)
}

func FuzzPreviewFromPartial(f *testing.F) {
	previewFromPartialSeeds(f, func(b []byte, h int) { f.Add(b, h) })
	f.Fuzz(checkPreviewFromPartial)
}

func FuzzPreviewFromPart(f *testing.F) {
	previewFromPartSeeds(f, func(b []byte, html bool, charset string, encoding string) { f.Add(b, html, charset, encoding) })
	f.Fuzz(checkPreviewFromPart)
}

// Parameters and FileName read any names and values (an IMAP server's structure is hostile)
// without a panic, into a name of valid UTF-8 with no control character or path.
func FuzzParameters(f *testing.F) {
	for _, p := range trickyParameters {
		f.Add(p[0], p[1], p[2], p[3])
	}
	f.Fuzz(checkFileName)
}
