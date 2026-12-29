// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package textcodec

import (
	"testing"
	"unicode/utf8"
)

func FuzzQuotedPrintable(f *testing.F) {
	for _, s := range []string{"a=3Db=\r\nc=\nd =ZZ", "=E5=e4=", "=\r", "_=5F_", "=", "=4"} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}
	f.Fuzz(func(t *testing.T, in []byte, header bool) {
		if out := QuotedPrintable(in, header); len(out) > len(in) {
			t.Errorf("%q read as %d bytes", in, len(out))
		}
	})
}

func FuzzLatin1(f *testing.F) {
	f.Add([]byte("\xe5\xe4\xf6"))
	f.Fuzz(func(t *testing.T, in []byte) {
		if out := Latin1(in); !utf8.ValidString(out) || utf8.RuneCountInString(out) != len(in) {
			t.Errorf("%q read as %q", in, out)
		}
	})
}
