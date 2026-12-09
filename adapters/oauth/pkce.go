// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// Request is one sign-in's state and PKCE verifier (RFC 7636): the state to check the redirect
// with, the verifier to redeem its code with. Neither leaves memory, and printing a Request shows
// neither.
type Request struct {
	State, Verifier string
}

// NewRequest is a fresh state and verifier, 32 random bytes each in base64url.
func NewRequest() Request {
	return Request{State: random32(), Verifier: random32()}
}

// Format prints nothing of the request.
func (Request) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("oauth.Request(redacted)")) }

// Challenge is the verifier's S256 code challenge.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func random32() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return base64.RawURLEncoding.EncodeToString(b[:])
}
