// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package doh

import "testing"

// parseDoHAnswerSeeds are FuzzParseDoHAnswer's seeds.
func parseDoHAnswerSeeds(_ testing.TB, add func(data []byte)) {
	add([]byte(`{"Status":0,"Answer":[{"type":33,"data":"10 5 993 mail.example.org."}]}`))
	add([]byte(`{"Status":0,"Answer":[{"type":15,"data":"10 mail.example.org."}]}`))
	add([]byte(`{"Status":0,"Answer":[{"type":1e400,"data":null}]}`))
	add([]byte(`{"Status":"0","Answer":{}}`))
	add([]byte(`[]`))
}

func checkParseDoHAnswer(t *testing.T, data []byte) {
	if n := len(parseSRV(data)); n > maxRecords {
		t.Fatalf("%d SRV records", n)
	}
	if n := len(parseMX(data)); n > maxRecords {
		t.Fatalf("%d MX records", n)
	}
}
