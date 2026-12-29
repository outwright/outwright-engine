// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package jmap

import (
	"testing"
)

func FuzzVerificationCode(f *testing.F) {
	verificationCodeSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkVerificationCode)
}

func FuzzSessionBody(f *testing.F) {
	check := sessionBodyRig(f, func(b []byte) { f.Add(b) })
	f.Fuzz(check)
}

func FuzzSetAnswer(f *testing.F) {
	setAnswerSeeds(f, func(b []byte) { f.Add(b) })
	f.Fuzz(checkSetAnswer)
}

// Any host text reads without a panic, as a host and a port a connection can be made to or as
// malformed.
func FuzzEndpointOf(f *testing.F) {
	endpointOfSeeds(f, func(text string) { f.Add(text) })
	f.Fuzz(checkEndpointOf)
}

// Any problem answer reads without a panic, as one of the request-level errors' names or none.
func FuzzProblemType(f *testing.F) {
	for _, s := range []string{`{"type":"urn:ietf:params:jmap:error:limit","limit":"maxSizeRequest"}`,
		`{"type":"urn:ietf:params:jmap:error:notJSON"}`, `{"type":"about:blank","detail":"x"}`, `{"type":7}`, `[`, ``} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		switch got := ProblemType(body); got {
		case "", "limit", "not_json", "not_request", "unknown_capability":
		default:
			t.Fatalf("ProblemType(%q) = %q", body, got)
		}
	})
}
