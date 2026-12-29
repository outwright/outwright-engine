// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"
)

// parseQuerySeeds are FuzzParseQuery's seeds, run as unit cases by TestParseQuerySeeds.
func parseQuerySeeds(_ testing.TB, add func(s string)) {
	for _, seed := range []string{"from:bo is:unread", `subject:"a b`, "size:>5", "after:2026-11-19", `"`, "::", "is:", "ä:ö"} {
		add(seed)
	}
}

func checkParseQuery(t *testing.T, s string) {
	q, err := ParseQuery(s)
	if err != nil {
		return
	}
	for _, list := range [][]string{q.From, q.To, q.Subject} {
		for _, v := range list {
			if v == "" {
				t.Errorf("%q: an empty value", s)
			}
		}
	}
	if len(q.Text) > len(s) {
		t.Errorf("%q: the text grew", s)
	}
}
