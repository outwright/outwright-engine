// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package app

import (
	"strings"
	"testing"
)

// FuzzSecretKeys feeds the keychain's key list whatever the phone may answer: it never panics and
// never yields a key the keychain could not hold.
func FuzzSecretKeys(f *testing.F) {
	for _, seed := range []string{"", "\n", "imap/a1\nrefresh/a2", "a\n\nb\n", "a\x00b\nc"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, lines string) {
		for _, key := range keyList(lines) {
			if key == "" || strings.Contains(key, "\n") {
				t.Fatalf("listed %q", key)
			}
		}
	})
}
