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
