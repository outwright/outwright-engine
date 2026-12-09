// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import "testing"

// Minutes are written as a person says them: 15m, 1h, 2d, or a plain number of minutes.
func TestMinutesAsAPersonWritesThem(t *testing.T) {
	for word, want := range map[string]string{"15": "15", "15m": "15", "1h": "60", "2d": "2880", "1w": "10080", "0m": "0"} {
		if got, err := parseMinutes(word); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", word, got, err, want)
		}
	}
	for _, word := range []string{"", "m", "-5m", "1.5h", "soon", "1y", "99999999999999999999d", "9999d", "5w"} {
		if got, err := parseMinutes(word); err == nil {
			t.Errorf("%q: took it as %q", word, got)
		}
	}
}
