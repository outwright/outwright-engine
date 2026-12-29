// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/model"
)

// Tokens is what a token request gave. The access token lives in memory only; the refresh token
// goes to the secret store.
type Tokens struct {
	Access model.Secret
	// Refresh is zero when the answer carried none.
	Refresh model.Secret
	Expires time.Time
	// Identity is who signed in, from the id token; nil without one or when it names no address and no
	// tenant. Address is empty when the token names only the tenant.
	Identity *Identity
	// Scopes is what the token was granted: the answer's scope, else what was asked for (RFC 6749
	// section 5.1), at most maxScopes.
	Scopes []string
	// Username is the answer's username (the profile's section 3.5): the user name the account
	// signs in as, cleaned and capped as Identity.Address; "" when the answer has none.
	Username string
}

// Identity is who signed in, from the id token's claims (preferred_username or email, name, tid).
// The id token is read, not verified: it came straight from the token endpoint over TLS and only
// names the account; it grants nothing.
type Identity struct {
	Address, Name string
	// Tenant is "" when the token names none.
	Tenant string
}

const (
	maxAnswer        = 64 << 10
	maxIDTokenClaims = 16 << 10
	// maxScopes is the most granted scopes read from an answer.
	maxScopes = 256
	// maxLifetime bounds expires_in, far above the usual hour.
	maxLifetime = 365 * 24 * time.Hour
)

// withDefaults is l with each zero bound the usual one.
func (l Limits) withDefaults() Limits {
	if l.Answer <= 0 {
		l.Answer = maxAnswer
	}
	if l.IDClaims <= 0 {
		l.IDClaims = maxIDTokenClaims
	}
	if l.Scopes <= 0 {
		l.Scopes = maxScopes
	}
	return l
}

// answer is a token endpoint's answer (RFC 6749 sections 5.1 and 5.2).
type answer struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	TokenType    *string         `json:"token_type"`
	ExpiresIn    json.RawMessage `json:"expires_in"`
	IDToken      *string         `json:"id_token"`
	Scope        json.RawMessage `json:"scope"`
	Username     json.RawMessage `json:"username"`
	Error        string          `json:"error"`
	// ErrorDescription is read for its reason number alone (reasonNumber).
	ErrorDescription string `json:"error_description"`
}

// parseTokens is the tokens in an answer from the token endpoint, or the typed reason it is not
// one.
func parseTokens(body []byte, status int, now time.Time) (Tokens, error) {
	return parseTokensWithin(body, status, now, Limits{})
}

// parseTokensWithin is parseTokens within limits.
func parseTokensWithin(body []byte, status int, now time.Time, lim Limits) (Tokens, error) {
	lim = lim.withDefaults()
	if len(body) > lim.Answer {
		return Tokens{}, fail(KindMalformed)
	}
	var a answer
	valid := json.Unmarshal(body, &a) == nil
	if status != 200 {
		if (status == 400 || status == 401) && valid && a.Error != "" {
			return Tokens{}, refusal(a.Error, a.ErrorDescription)
		}
		return Tokens{}, &Error{Kind: KindHTTP, Status: status}
	}
	// A rotated refresh token is kept whatever else the answer holds: the provider may have
	// retired the one redeemed, so an answer that will not do still hands it on (Error.Refresh).
	var rotated model.Secret
	var carried struct {
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &carried) == nil && carried.RefreshToken != "" {
		rotated = model.NewSecret(carried.RefreshToken)
	}
	malformed := &Error{Kind: KindMalformed, Refresh: rotated}
	if !valid || a.AccessToken == "" || (a.TokenType != nil && !strings.EqualFold(*a.TokenType, "Bearer")) {
		return Tokens{}, malformed
	}
	lifetime, ok := parseLifetime(a.ExpiresIn)
	if !ok {
		return Tokens{}, malformed
	}
	t := Tokens{Access: model.NewSecret(a.AccessToken), Expires: now.Add(lifetime), Refresh: rotated}
	var scope string
	if len(a.Scope) > 0 && json.Unmarshal(a.Scope, &scope) == nil {
		t.Scopes = scopeList(scope, lim.Scopes)
	}
	var username string
	if len(a.Username) > 0 && json.Unmarshal(a.Username, &username) == nil {
		t.Username = clean(username, 320)
	}
	if a.IDToken != nil {
		who, err := identity(*a.IDToken, lim.IDClaims)
		if err != nil {
			var e *Error
			if errors.As(err, &e) {
				return Tokens{}, &Error{Kind: e.Kind, Code: e.Code, Status: e.Status, Refresh: rotated}
			}
			return Tokens{}, malformed
		}
		t.Identity = who
	}
	return t, nil
}

// scopeList is a scope parameter's scopes (RFC 6749 section 3.3), at most limit; nil for none.
func scopeList(scope string, limit int) []string {
	var out []string
	for _, s := range strings.Fields(scope) {
		if len(out) == limit {
			break
		}
		out = append(out, s)
	}
	return out
}

// parseLifetime is expires_in, a number or a numeric string, clamped to [0, maxLifetime].
func parseLifetime(raw json.RawMessage) (time.Duration, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var seconds float64
	if err := json.Unmarshal(raw, &seconds); err != nil {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return 0, false
		}
		seconds = v
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, false
	}
	seconds = min(max(seconds, 0), maxLifetime.Seconds())
	return time.Duration(seconds) * time.Second, true
}

// identity is who an id token's payload names; nil when it names no address and no tenant (a token
// naming only the tenant, as a renewal's may, has an empty Address: it signs nobody in). An id token that
// is not a JWS compact serialization with a JSON payload is malformed.
func identity(token string, maxClaims int) (*Identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(parts[1]) > (maxClaims/3+1)*4 {
		return nil, fail(KindMalformed)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil || len(payload) == 0 || len(payload) > maxClaims {
		return nil, fail(KindMalformed)
	}
	var claims struct {
		PreferredUsername *string `json:"preferred_username"`
		Email             *string `json:"email"`
		Name              string  `json:"name"`
		Tid               string  `json:"tid"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return nil, fail(KindMalformed)
	}
	address := claims.PreferredUsername
	if address == nil {
		address = claims.Email
	}
	who := Identity{Name: clean(claims.Name, 256), Tenant: clean(claims.Tid, 64)}
	if address != nil {
		who.Address = clean(*address, 320)
	}
	if who.Address == "" && who.Tenant == "" {
		return nil, nil
	}
	return &who, nil
}

// clean drops control and format characters, trims spaces and caps a claim at limit characters.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimFunc(s, func(r rune) bool { return r == ' ' || r == '\t' || unicode.Is(unicode.Zs, r) })
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit])
	}
	return s
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
