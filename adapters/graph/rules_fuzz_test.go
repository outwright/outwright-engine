// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package graph

import "testing"

// FuzzMessageRules reads arbitrary bytes as a rules listing: none may panic, and what is read keeps
// to its caps.
func FuzzMessageRules(f *testing.F) {
	f.Add([]byte(`{"value":[{"id":"r1","displayName":"Outwright blocked senders","sequence":1,"isEnabled":true,"conditions":{"fromAddresses":[{"emailAddress":{"address":"a@example.org"}}]},"actions":{"moveToFolder":"junk","stopProcessingRules":true}}]}`))
	f.Add([]byte(`{"value":[{"id":7,"sequence":1e99,"conditions":{"fromAddresses":[{"emailAddress":{"address":""}}]}}]}`))
	f.Add([]byte(`{"value":null}`))
	for _, b := range arbitraryJSON(64, []string{`{`, `}`, `[`, `]`, `"value":`, `"id":"r"`, `"conditions":`, `"fromAddresses":`,
		`"emailAddress":`, `"address":"a@example.org"`, `"actions":`, `"moveToFolder":"j"`, `,`, `null`, `1`}) {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		rules, err := parseRules(data)
		if err != nil {
			return
		}
		if len(rules) > maxRules {
			t.Fatalf("%d rules read", len(rules))
		}
		for _, r := range rules {
			if r.ID == "" || len(r.FromAddresses) > maxRuleAddresses {
				t.Fatalf("read %+v", r)
			}
			for _, a := range r.FromAddresses {
				if a == "" || len(a) > maxRuleAddress {
					t.Fatalf("address %q read", a)
				}
			}
		}
	})
}
