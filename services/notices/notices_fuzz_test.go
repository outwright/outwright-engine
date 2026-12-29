// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package notices

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// FuzzPlan: any rows, names, locale and limit give at most limit+1 notices (a summary and the
// newest limit), each with an id under the account's prefix, and never a panic.
func FuzzPlan(f *testing.F) {
	f.Add(uint8(3), "Alice", "sv-SE", 2, "Hello", false)
	f.Add(uint8(0), "", "", 0, "", true)
	f.Add(uint8(40), "\x00", "xx_YY", -1, "\xff\xfe", true)
	f.Fuzz(func(t *testing.T, count uint8, name, locale string, limit int, subject string, protected bool) {
		rows := make([]model.MessageRow, int(count)%64)
		for i := range rows {
			rows[i] = model.MessageRow{Account: "acc", Subject: subject, IsProtected: protected, From: model.Address{Name: name}}
		}
		got := Plan(rows, name, locale, limit)
		shown := limit
		if shown <= 0 {
			shown = Limit
		}
		if len(rows) == 0 && got != nil {
			t.Fatalf("notices of no mail: %d", len(got))
		}
		if len(got) > shown+1 {
			t.Fatalf("%d notices for limit %d", len(got), shown)
		}
		for _, n := range got {
			if !strings.HasPrefix(n.ID, IDPrefix) {
				t.Fatalf("id %q", n.ID)
			}
		}
	})
}
