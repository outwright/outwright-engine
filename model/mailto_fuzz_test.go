// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"net/mail"
	"strings"
	"testing"
)

// FuzzParseMailto reads any text as a mailto link, as another app hands one over: nothing panics,
// the bounds hold, every address read is one address with no control character, no address comes
// twice, and the subject holds no line break.
func FuzzParseMailto(f *testing.F) {
	for _, seed := range []string{
		"mailto:anna@example.org?cc=bo@example.org&subject=Hi&body=a%0D%0Ab",
		"MAILTO:a@example.org,A@example.org?to=b@example.org&bcc=c@example.org",
		"mailto:?subject=x%0D%0ABcc:%20y@example.org",
		"mailto:%22Bo%20Ek%22%20%3Cbo@example.org%3E",
		"mailto:a@example.org?body=%ZZ&subject=%",
		"https://example.org", "mailto:", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, uri string) {
		m, ok := ParseMailto(uri)
		if !ok {
			return
		}
		all := append(append(append([]string{}, m.To...), m.Cc...), m.Bcc...)
		if len(all) > maxMailtoAddresses || len(m.Body) > maxMailtoBody || len(m.Subject) > maxUnsubscribeText {
			t.Fatalf("past the bounds: %d addresses, body %d, subject %d", len(all), len(m.Body), len(m.Subject))
		}
		seen := map[string]bool{}
		for _, a := range all {
			if strings.IndexFunc(a, isControl) >= 0 || seen[strings.ToLower(a)] {
				t.Fatalf("address %q", a)
			}
			if _, err := mail.ParseAddress(a); err != nil {
				t.Fatalf("not an address: %q", a)
			}
			seen[strings.ToLower(a)] = true
		}
		if strings.ContainsAny(m.Subject, "\r\n") || strings.Contains(m.Body, "\r") {
			t.Fatalf("subject %q, body %q", m.Subject, m.Body)
		}
	})
}
