// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz && darwin

package darwin

import (
	"strings"
	"testing"
)

// FuzzAccountList reads whatever the keychain's list may answer: no panic, and never a key the
// keychain could not hold.
func FuzzAccountList(f *testing.F) {
	for _, seed := range []string{"", "\x00", "password/a1\x00refresh/a2\x00", "a\x00\x00b", "no end"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		for _, key := range accountList(raw) {
			if key == "" || strings.ContainsRune(key, 0) {
				t.Fatalf("listed %q", key)
			}
		}
	})
}
