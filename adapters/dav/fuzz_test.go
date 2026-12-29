// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package dav

import (
	"strings"
	"testing"
)

func FuzzParseMultistatus(f *testing.F) {
	f.Add([]byte(fixture))
	f.Add([]byte(laughs))
	f.Add(utf16LE(laughs))
	f.Add([]byte(`<d:multistatus xmlns:d="DAV:"><d:response>` + strings.Repeat("<d:prop>", 100)))
	f.Fuzz(checkParse)
}

// Any refusal's body reads without a panic, as a condition of letters, digits and '-' or none.
func FuzzCondition(f *testing.F) {
	for _, s := range []string{`<d:error xmlns:d="DAV:"><d:need-privileges/></d:error>`,
		`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-calendar-data/></D:error>`,
		`<error><x/></error>`, `<d:error xmlns:d="DAV:">`, ``, `<<<`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		got := Condition(body)
		if len(got) > maxCondition || strings.Trim(got, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			t.Fatalf("Condition(%q) = %q", body, got)
		}
	})
}
