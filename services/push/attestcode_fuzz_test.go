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
// code built from it is one too, and only an attestation's or assertion's code rules a key out.
func FuzzAttestCode(f *testing.F) {
	for _, seed := range []string{"the assertion failed [attest.assert.invalid_key]", "[attest.key.keychain_-25308]",
		"[attest.", "]", "[", "[]", "[attest.]", "x [attest.a.b] y", "[attest.é]", "", "[attest.attest.invalid_input]",
		"[attest.assert.server_unavailable]", "[attest.attest.]", "[attest.attest]"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		code := attestCode(errors.New(text))
		unusable := isUnusableKey(errors.New(text))
		reason := attestReason(errors.New(text))
		if mendedByWaiting(errors.New(text)) && code == "" {
			t.Fatalf("a wait mends %q, which has no code", text)
		}
		if !strings.HasSuffix(code, reason) || (code == "" && reason != "") {
			t.Fatalf("reason %q of %q", reason, code)
		}
		if code == "" {
			if unusable {
				t.Fatalf("an unusable key without a code: %q", text)
			}
			return
		}
		if unusable && !strings.HasPrefix(code, "attest.attest.") && !strings.HasPrefix(code, "attest.assert.") {
			t.Fatalf("an unusable key from %q", code)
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
