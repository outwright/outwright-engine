// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import "testing"

// A push address over plain http is taken only on this computer: localhost with a final dot or
// not, never an address with one (a name DNS is asked for).
func TestPushURLLoopbackWithFinalDot(t *testing.T) {
	for text, want := range map[string]bool{
		"http://localhost./v1/push/a": true, "http://127.0.0.1./v1/push/a": false, "http://127.0.0.2/v1/push/a": true,
		"http://example.org/v1/push/a": false, "https://example.org/v1/push/a": true,
	} {
		_, err := pushURL(text)
		if got := err == nil; got != want {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}
