// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import "testing"

// Every character that could forge a line or turn the text around is unsafe to show; ordinary
// letters, spaces and marks are not.
func TestUnsafeToShow(t *testing.T) {
	for _, r := range []rune{0, '\n', '\r', '\t', 0x1b, 0x7f, 0x85, 0x2028, 0x2029, 0x200e, 0x200f,
		0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069} {
		if !UnsafeToShow(r) {
			t.Errorf("U+%04X is shown", r)
		}
	}
	for _, r := range []rune{'a', ' ', 'ö', '…', 0x200d, 'א'} {
		if UnsafeToShow(r) {
			t.Errorf("U+%04X is removed", r)
		}
	}
}
