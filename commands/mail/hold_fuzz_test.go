// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Any value of mail.write's hold is a wait from none to model.MaxHold, never a panic.
func FuzzWriteHold(f *testing.F) {
	for _, seed := range []string{"", "0", "10", "60", "61", "600", "-5", "9223372036854775807", "-9223372036854775808",
		"1e3", " 10", "10s", "٣"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if d := holdOf(text); d < 0 || d > model.MaxHold {
			t.Fatalf("hold %q is %v", text, d)
		}
	})
}
