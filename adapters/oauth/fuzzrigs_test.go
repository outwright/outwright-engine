// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
	"unicode/utf8"
)

// The rigs of the fuzz tests: each sets up what its fuzz test reads against, hands its seeds to
// add and gives back its check. TestTheParsersKeepTheirBounds runs every seed through its check.

const metaEndpoint = "https://jmap.example.org/session"

// resourceMetadataRig sets up what FuzzResourceMetadata reads against, hands its seeds to add and
// gives back its check; TestResourceMetadataSeeds runs the seeds as unit cases.
func resourceMetadataRig(f testing.TB, add func(body []byte)) func(*testing.T, []byte) {
	for _, seed := range []string{
		`{"resource":"https://jmap.example.org/session","authorization_servers":["https://a.example.org"]}`,
		`{"resource":"https://jmap.example.org/session","authorization_servers":["http://a.example.org","ftp://x"],"protected_resources":[1]}`,
		`{"resource":"https://other.example.org","authorization_servers":["https://a.example.org"]}`,
		`{"resource":"https://jmap.example.org/session","authorization_servers":[]}`,
		`[]`, ``,
	} {
		add([]byte(seed))
	}
	return func(t *testing.T, body []byte) {
		m, err := parseResourceMetadata(body, metaEndpoint)
		if err != nil {
			if !errors.Is(err, ErrNoOffer) {
				t.Fatalf("not ErrNoOffer: %v", err)
			}
			return
		}
		if m.Resource != metaEndpoint || len(m.AuthorizationServers) == 0 || len(m.AuthorizationServers) > maxEntries ||
			len(m.ProtectedResources) > maxEntries {
			t.Fatalf("metadata out of bounds: %+v", m)
		}
		for _, s := range append(m.AuthorizationServers, m.ProtectedResources...) {
			if !secureURL(s) {
				t.Fatalf("not a secure URL: %q", s)
			}
		}
	}
}

const metaIssuer = "https://a.example.org"

// serverMetadataRig is FuzzServerMetadata's rig, as resourceMetadataRig.
func serverMetadataRig(f testing.TB, add func(body []byte)) func(*testing.T, []byte) {
	for _, seed := range []string{
		`{"issuer":"https://a.example.org","authorization_endpoint":"https://a.example.org/a","token_endpoint":"https://a.example.org/t",` +
			`"registration_endpoint":"https://a.example.org/r","code_challenge_methods_supported":["S256"],"scopes_supported":["a","b c","\"",""]}`,
		`{"issuer":"https://a.example.org","authorization_endpoint":"http://a.example.org/a","token_endpoint":"https://a.example.org/t"}`,
		`{"issuer":"https://a.example.org/","authorization_endpoint":"https://a.example.org/a","token_endpoint":"https://a.example.org/t"}`,
		`{"issuer":"https://a.example.org","client_id_metadata_document_supported":"yes"}`,
		`null`, ``,
	} {
		add([]byte(seed))
	}
	return func(t *testing.T, body []byte) {
		m, err := parseServerMetadata(body, metaIssuer)
		if err != nil {
			if !errors.Is(err, ErrNoOffer) {
				t.Fatalf("not ErrNoOffer: %v", err)
			}
			return
		}
		if m.Issuer != metaIssuer || !secureURL(m.Authorize) || !secureURL(m.Token) ||
			(m.Registration != "" && !secureURL(m.Registration)) || len(m.Scopes) > maxScopes {
			t.Fatalf("metadata out of bounds: %+v", m)
		}
		for _, s := range m.Scopes {
			if !scopeToken(s) {
				t.Fatalf("not a scope: %q", s)
			}
		}
	}
}

// openIDConfigurationRig is FuzzOpenIDConfiguration's rig, as resourceMetadataRig.
func openIDConfigurationRig(f testing.TB, add func(body []byte)) func(*testing.T, []byte) {
	for _, seed := range []string{
		`{"status":"invalid_token","openid-configuration":"https://a.example.org/.well-known/openid-configuration"}`,
		`{"status":"invalid_token","openid-configuration":"http://a.example.org/"}`,
		`{"openid-configuration":["x"]}`, `{`, ``,
	} {
		add([]byte(seed))
	}
	return func(t *testing.T, body []byte) {
		if u, ok := OpenIDConfiguration(body); ok && !secureURL(u) {
			t.Fatalf("not a secure URL: %q", u)
		}
	}
}

// registrationRig is FuzzRegistration's rig: any answer, any status, is a registration or a typed
// error.
func registrationRig(f testing.TB, add func(body []byte, status int)) func(*testing.T, []byte, int) {
	for _, seed := range []string{
		`{"client_id":"c-1","client_secret":"s","redirect_uris":["http://127.0.0.1/"]}`,
		`{"error":"invalid_redirect_uri","error_description":"no"}`,
		`{"client_id":"c\u0000"}`, `{"client_id":7}`, ``,
	} {
		for _, status := range []int{200, 201, 400, 500, -1} {
			add([]byte(seed), status)
		}
	}
	return func(t *testing.T, body []byte, status int) {
		r, err := parseRegistration(body, status)
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("untyped error %v", err)
			}
			return
		}
		if r.ClientID == "" || len(r.ClientID) > maxClientID || clean(r.ClientID, maxClientID) != r.ClientID {
			t.Fatalf("client id out of bounds: %q", r.ClientID)
		}
	}
}

// deviceAnswerRig sets up what FuzzDeviceAnswer reads against, hands its seeds to add and gives
// back its check.
func deviceAnswerRig(f testing.TB, add func(body []byte, status int)) func(*testing.T, []byte, int) {
	for _, seed := range []string{
		`{"device_code":"d","user_code":"WDJB-MJHT","verification_uri":"https://auth.example.org/device",` +
			`"verification_uri_complete":"https://auth.example.org/device?user_code=WDJB-MJHT","expires_in":600,"interval":5}`,
		`{"device_code":"d","user_code":"u","verification_uri":"http://evil.example.org/","expires_in":600}`,
		`{"error":"invalid_client"}`, `{"expires_in":-1}`, ``,
	} {
		for _, status := range []int{200, 400, 500} {
			add([]byte(seed), status)
		}
	}
	return func(t *testing.T, body []byte, status int) {
		dc, err := parseDeviceCode(body, status)
		if err != nil {
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("untyped error %v", err)
			}
			return
		}
		if !secureURL(dc.VerificationURI) || (dc.VerificationURIComplete != "" && !secureURL(dc.VerificationURIComplete)) ||
			dc.ExpiresIn <= 0 || dc.ExpiresIn > maxDeviceLife || dc.Interval <= 0 || dc.Interval > maxInterval ||
			len(dc.UserCode) > maxDeviceText || len(dc.DeviceCode) > maxDeviceText {
			t.Fatalf("a device code out of bounds: %+v", dc)
		}
	}
}

// tokenAnswerRig sets up what FuzzTokenAnswer reads against, hands its seeds to add and gives back
// its check.
func tokenAnswerRig(f testing.TB, add func(body []byte, status int)) func(*testing.T, []byte, int) {
	for _, seed := range []string{
		`{"access_token":"a","refresh_token":"r","token_type":"Bearer","expires_in":3600,"id_token":"e30.e30.e30"}`,
		`{"error":"invalid_grant","error_description":"gone"}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":-9223372036854775808}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":1e308,"id_token":"..."}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":"60"}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":60,"username":"jo\u0007 "}`,
		`{"access_token":"a","token_type":"Bearer","expires_in":60,"username":["jo"]}`,
		`{"access_token":"a","refresh_token":"r2","token_type":"MAC","expires_in":60}`,
		`{"access_token":"a","refresh_token":"r2","token_type":7}`,
		`{"refresh_token":"r2","id_token":"x.y"}`,
	} {
		for _, status := range []int{200, 400, 401, 500, -1} {
			add([]byte(seed), status)
		}
	}
	now := time.Now()
	return func(t *testing.T, body []byte, status int) {
		tokens, err := parseTokens(body, status, now)
		// A 200 carrying a refresh token never drops it, whatever else it holds.
		var carried struct {
			RefreshToken string `json:"refresh_token"`
		}
		if status == 200 && len(body) <= maxAnswer && json.Unmarshal(body, &carried) == nil && carried.RefreshToken != "" &&
			tokens.Refresh.Reveal() != carried.RefreshToken && RotatedRefresh(err).Reveal() != carried.RefreshToken {
			t.Fatalf("%q: the refresh token is dropped (%v)", body, err)
		}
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
		if utf8.RuneCountInString(tokens.Username) > 320 || clean(tokens.Username, 320) != tokens.Username {
			t.Fatalf("username not cleaned: %q", tokens.Username)
		}
	}
}

// runSeeds runs a one-input rig's seeds as unit cases.
func runSeeds(t *testing.T, rig func(testing.TB, func([]byte)) func(*testing.T, []byte)) {
	var seeds [][]byte
	check := rig(t, func(body []byte) { seeds = append(seeds, body) })
	for _, s := range seeds {
		check(t, s)
	}
}

// runSeeds2 runs a rig of a body and a status the same way.
func runSeeds2(t *testing.T, rig func(testing.TB, func([]byte, int)) func(*testing.T, []byte, int)) {
	var cases []func()
	var check func(*testing.T, []byte, int)
	check = rig(t, func(body []byte, status int) { cases = append(cases, func() { check(t, body, status) }) })
	for _, c := range cases {
		c()
	}
}

func TestTheParsersKeepTheirBounds(t *testing.T) {
	runSeeds(t, resourceMetadataRig)
	runSeeds(t, serverMetadataRig)
	runSeeds(t, openIDConfigurationRig)
	runSeeds2(t, registrationRig)
	runSeeds2(t, tokenAnswerRig)
	runSeeds2(t, deviceAnswerRig)
}
