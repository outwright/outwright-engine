// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package protocol

import (
	"testing"
	"unicode/utf8"
)

func FuzzDecodeFault(f *testing.F) {
	f.Add([]byte(`{"kind":"push.relay.refused","detail":"403"}`))
	f.Add([]byte(`{"detail":"x"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := DecodeFault(b)
		if err != nil {
			return
		}
		if got.Kind == "" || len(got.Detail) > MaxFaultDetail || (utf8.ValidString(string(b)) && !utf8.ValidString(got.Detail)) {
			t.Fatalf("bad fault from %q: %+v", b, got)
		}
	})
}
