// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package push

import (
	"errors"
	"strings"
	"testing"
)

// Any error text gives no code or one of a code's shape, bounded, never a panic; the journal's
// code built from it is one too.
func FuzzAttestCode(f *testing.F) {
	for _, seed := range []string{"the assertion failed [attest.assert.invalid_key]", "[attest.key.keychain_-25308]",
		"[attest.", "]", "[", "[]", "[attest.]", "x [attest.a.b] y", "[attest.é]", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		code := attestCode(errors.New(text))
		if code == "" {
			return
		}
		if len(code) > maxAttestCode || !strings.HasPrefix(code, "attest.") || !strings.Contains(text, code) {
			t.Fatalf("code %q of %q", code, text)
		}
		for _, r := range code {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
				t.Fatalf("code %q of %q", code, text)
			}
		}
		if renewCode(errors.New(text)) != "renew."+code {
			t.Fatalf("renew code of %q", text)
		}
	})
}
