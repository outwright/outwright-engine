// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"net/url"
	"testing"
)

// A token endpoint over plain http is allowed only on this computer: localhost with a final dot or
// not, never an address with one (a name DNS is asked for).
func TestSecureLoopbackWithFinalDot(t *testing.T) {
	for text, want := range map[string]bool{
		"http://localhost./token": true, "http://127.0.0.1./token": false, "http://127.0.0.2/token": true,
		"http://example.org/token": false, "https://example.org/token": true,
	} {
		u, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := secure(u); got != want {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}
