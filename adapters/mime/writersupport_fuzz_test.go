// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mime

import (
	"bytes"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

func FuzzQuotedPrintableWriter(f *testing.F) {
	f.Add(strings.Repeat("a", 74) + "From me\nFrom you")
	f.Add("tab\t \r\nend =\r")
	f.Fuzz(func(t *testing.T, text string) {
		encoded := encodeQuotedPrintable(text)
		for _, line := range bytes.Split(encoded, []byte("\r\n")) {
			if bytes.HasPrefix(line, []byte("From ")) || len(line) > 76 {
				t.Fatalf("%q wrote the line %q", text, line)
			}
		}
		lines := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
		if got, want := string(textcodec.QuotedPrintable(encoded, false)), strings.ReplaceAll(lines, "\n", "\r\n"); got != want {
			t.Fatalf("%q read back as %q", want, got)
		}
	})
}
