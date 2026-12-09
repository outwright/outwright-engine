// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import "testing"

// This computer is this computer however its name is written; an address with a final dot is a
// name DNS is asked for.
func TestLoopbackWithFinalDot(t *testing.T) {
	for host, want := range map[string]bool{"localhost.": true, "127.0.0.1.": false, "[::1]": true, "example.org": false} {
		if got := loopback(host); got != want {
			t.Errorf("%q: %v, want %v", host, got, want)
		}
	}
}
