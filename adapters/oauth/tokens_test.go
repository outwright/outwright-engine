// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// Lifetimes past either end are clamped: none below zero, none above a year.
func TestLifetimesAreClamped(t *testing.T) {
	now := time.Now()
	for body, want := range map[string]time.Duration{
		`{"access_token":"a","token_type":"Bearer","expires_in":-9223372036854775808}`: 0,
		`{"access_token":"a","token_type":"Bearer","expires_in":1e308}`:                maxLifetime,
		`{"access_token":"a","token_type":"Bearer","expires_in":"90"}`:                 90 * time.Second,
		`{"access_token":"a","expires_in":90}`:                                         90 * time.Second,
	} {
		tokens, err := parseTokens([]byte(body), 200, now)
		if err != nil || tokens.Expires.Sub(now) != want {
			t.Errorf("%s: %v, %v", body, tokens.Expires.Sub(now), err)
		}
	}
	for _, body := range []string{`{"access_token":"a","token_type":"Bearer","expires_in":"soon"}`, `{"access_token":"a","token_type":"Bearer"}`} {
		if _, err := parseTokens([]byte(body), 200, now); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// An id token whose payload is not JSON, or too big, or not base64url, is malformed.
func TestIDTokensThatAreNotOnesAreMalformed(t *testing.T) {
	for _, idToken := range []string{"a.b.c", "a.!!!.c", "a..c", "a." + strings.Repeat("e", 30_000) + ".c", "a.b.c.d"} {
		body := `{"access_token":"a","token_type":"Bearer","expires_in":60,"id_token":"` + idToken + `"}`
		if _, err := parseTokens([]byte(body), 200, time.Now()); !errors.Is(err, ErrMalformed) {
			t.Errorf("%.20s: %v", idToken, err)
		}
	}
}

// An id token naming no address names nobody; its claims lose control characters and are capped.
func TestTheIdentityIsCleanedAndCapped(t *testing.T) {
	payload := `{"preferred_username":" jk@example.org\u0007 ","name":"` + strings.Repeat("n", 300) + `","tid":"t\r\n1"}`
	who, err := identity("e30." + b64url([]byte(payload)) + ".c2ln")
	if err != nil || who == nil || who.Address != "jk@example.org" || len(who.Name) != 256 || who.Tenant != "t1" {
		t.Fatalf("%+v, %v", who, err)
	}
	who, err = identity("e30." + b64url([]byte(`{"name":"x"}`)) + ".c2ln")
	if err != nil || who != nil {
		t.Errorf("no address: %+v, %v", who, err)
	}
	who, err = identity("e30." + b64url([]byte(`{"email":"jk@example.org"}`)) + ".c2ln")
	if err != nil || who == nil || who.Address != "jk@example.org" {
		t.Errorf("email claim: %+v, %v", who, err)
	}
}

// A renewal's id token may carry the tenant and no address: the tenant is kept, the identity names
// nobody (sign-in refuses it for want of an address).
func TestAnIDTokenWithATenantAndNoAddressKeepsTheTenant(t *testing.T) {
	who, err := identity("e30." + b64url([]byte(`{"tid":"t-1"}`)) + ".c2ln")
	if err != nil || who == nil || who.Tenant != "t-1" || who.Address != "" {
		t.Errorf("%+v, %v", who, err)
	}
	if who, err := identity("e30." + b64url([]byte(`{"tid":"\u0007"}`)) + ".c2ln"); err != nil || who != nil {
		t.Errorf("an empty tenant: %+v, %v", who, err)
	}
}

// tokenAnswerRig sets up what FuzzTokenAnswer reads against, hands its seeds to add and gives back
// its check; TestTokenAnswerSeeds runs the seeds as unit cases.
func tokenAnswerRig(f testing.TB, add func(body []byte, status int)) func(*testing.T, []byte, int) {
	for _, seed := range []string{
		`{"access_token":"a","refresh_token":"r","token_type":"Bearer","expires_in":3600,"id_token":"e30.e30.e30"}`,
		`{"error":"invalid_grant","error_description":"gone"}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":-9223372036854775808}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":1e308,"id_token":"..."}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":"60"}`,
	} {
		for _, status := range []int{200, 400, 401, 500, -1} {
			add([]byte(seed), status)
		}
	}
	now := time.Now()
	return func(t *testing.T, body []byte, status int) {
		tokens, err := parseTokens(body, status, now)
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("untyped error %v", err)
			}
			return
		}
		if tokens.Access.IsZero() || tokens.Expires.Before(now) || tokens.Expires.After(now.Add(maxLifetime)) {
			t.Fatalf("tokens out of bounds: %v", tokens.Expires)
		}
	}
}

func TestTokenAnswerSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte, int)
	check = tokenAnswerRig(t, func(body []byte, status int) { cases = append(cases, func() { check(t, body, status) }) })
	for _, c := range cases {
		c()
	}
}
