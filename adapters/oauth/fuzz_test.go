// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package oauth

import (
	"testing"
)

// FuzzTokenAnswer: any answer from a token endpoint, any status, is tokens or a typed error.
func FuzzTokenAnswer(f *testing.F) {
	check := tokenAnswerRig(f, func(body []byte, status int) { f.Add(body, status) })
	f.Fuzz(check)
}

// FuzzResourceMetadata: any protected-resource metadata is this resource's offer or ErrNoOffer.
func FuzzResourceMetadata(f *testing.F) {
	check := resourceMetadataRig(f, func(body []byte) { f.Add(body) })
	f.Fuzz(check)
}

// FuzzServerMetadata: any authorization server metadata is this issuer's offer or ErrNoOffer.
func FuzzServerMetadata(f *testing.F) {
	check := serverMetadataRig(f, func(body []byte) { f.Add(body) })
	f.Fuzz(check)
}

// FuzzOpenIDConfiguration: any OAUTHBEARER failure names a secure URL or none.
func FuzzOpenIDConfiguration(f *testing.F) {
	check := openIDConfigurationRig(f, func(body []byte) { f.Add(body) })
	f.Fuzz(check)
}

// FuzzRegistration: any answer from a registration endpoint, any status, is a client id or a
// typed error.
func FuzzRegistration(f *testing.F) {
	check := registrationRig(f, func(body []byte, status int) { f.Add(body, status) })
	f.Fuzz(check)
}

// FuzzDeviceAnswer: any answer from a device authorization endpoint, any status, is a device code
// within bounds or a typed error.
func FuzzDeviceAnswer(f *testing.F) {
	check := deviceAnswerRig(f, func(body []byte, status int) { f.Add(body, status) })
	f.Fuzz(check)
}
