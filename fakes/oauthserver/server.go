// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package oauthserver is an OAuth 2.0 authorization server on 127.0.0.1 for tests, a port of
// Sources/OutwrightFakes/FakeOAuthServer. It checks PKCE (S256), the client id and the redirect
// URI, refuses a client secret, rotates refresh tokens and issues synthetic, unsigned id tokens.
//
// Its authorize endpoint shows no page: it redirects at once to the request's redirect URI with
// a code for the request's challenge and its state, as a browser whose owner said yes would come
// back. A test can also ask IssueCode for the code directly.
package oauthserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/httpserver"
)

// Config is the server's registration and the identity it signs in. Zero fields take the
// defaults: client id "test-client", any loopback http redirect URI, jk@example.org.
type Config struct {
	ClientID string
	// Redirect is the one redirect URI the client must send; "" takes any http URI on 127.0.0.1 or
	// localhost (RFC 8252's loopback redirect, on whatever port).
	Redirect string
	Address  string
	Name     string
	Tenant   string
	// OnIssue, when set, is told each access token issued and the scope it was asked for, before
	// the client has it: a fake resource server accepts the token in time.
	OnIssue func(access, scope string)
}

// Server is a running fake authorization server.
type Server struct {
	cfg Config
	// URL is the server's base, http://127.0.0.1:port.
	URL string
	// Authorize and Token are its endpoints.
	Authorize, Token string

	mu            sync.Mutex
	issued        []string
	requests      int
	scopes        []string
	expiresIn     int
	codes         map[string]grant
	refreshTokens map[string]bool
	revoked       map[string]bool
	scripted      []httpserver.Response
	authorizeErr  string
	counter       int
}

// grant is what a code was issued for.
type grant struct{ challenge, redirect string }

// Start starts a server for the length of the test.
func Start(t testing.TB, c Config) *Server {
	t.Helper()
	if c.ClientID == "" {
		c.ClientID = "test-client"
	}
	if c.Address == "" {
		c.Address = "jk@example.org"
	}
	if c.Name == "" {
		c.Name = "G Ekström"
	}
	if c.Tenant == "" {
		c.Tenant = "tenant-1"
	}
	s := &Server{cfg: c, expiresIn: 3600, codes: map[string]grant{}, refreshTokens: map[string]bool{}, revoked: map[string]bool{}}
	h := httpserver.Start(t, s.handle)
	s.URL = h.URL
	s.Authorize = h.URL + "/oauth2/authorize"
	s.Token = h.URL + "/oauth2/token"
	return s
}

// ClientID is the registered client id.
func (s *Server) ClientID() string { return s.cfg.ClientID }

// IssueCode is the code the browser would bring back for a request with this challenge and
// redirect URI.
func (s *Server) IssueCode(challenge, redirect string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issueCode(challenge, redirect)
}

func (s *Server) issueCode(challenge, redirect string) string {
	s.counter++
	code := fmt.Sprintf("code-%d", s.counter)
	s.codes[code] = grant{challenge: challenge, redirect: redirect}
	return code
}

// Revoke stops the refresh token working, as when the owner revokes the app's access.
func (s *Server) Revoke(refresh string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked[refresh] = true
}

// Script answers the next token requests with these, in order, before normal service.
func (s *Server) Script(answers ...httpserver.Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripted = append(s.scripted, answers...)
}

// SetExpiresIn is the lifetime given to new access tokens, in seconds.
func (s *Server) SetExpiresIn(seconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiresIn = seconds
}

// RefuseAuthorize makes the authorize endpoint come back with this error code (such as
// "access_denied") instead of a code, as when the owner says no.
func (s *Server) RefuseAuthorize(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authorizeErr = code
}

// Issued is every access token issued, oldest first.
func (s *Server) Issued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.issued...)
}

// Requests is how many token requests came (scripted ones included).
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// Scopes is the scope of each unscripted token request, oldest first.
func (s *Server) Scopes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.scopes...)
}

// Answer is a token endpoint's JSON answer, for Script.
func Answer(access, refresh string, expiresIn int) httpserver.Response {
	return httpserver.JSON(200, fmt.Sprintf(`{"token_type":"Bearer","access_token":%q,"refresh_token":%q,"expires_in":%d}`,
		access, refresh, expiresIn))
}

func (s *Server) handle(r httpserver.Request) httpserver.Response {
	path, query, _ := strings.Cut(r.Path, "?")
	switch {
	case r.Method == "GET" && path == "/oauth2/authorize":
		return s.authorize(query)
	case r.Method == "POST" && path == "/oauth2/token":
		return s.token(r.Body)
	}
	return httpserver.Response{Status: 404}
}

// authorize redirects to the request's redirect URI with a code and the state, or the scripted
// error.
func (s *Server) authorize(query string) httpserver.Response {
	q, err := url.ParseQuery(query)
	if err != nil || q.Get("client_id") != s.cfg.ClientID || q.Get("code_challenge") == "" ||
		q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" || !s.redirectAllowed(q.Get("redirect_uri")) {
		return httpserver.Response{Status: 400}
	}
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		return httpserver.Response{Status: 400}
	}
	s.mu.Lock()
	refusal := s.authorizeErr
	answer := url.Values{"state": {q.Get("state")}}
	if refusal != "" {
		answer.Set("error", refusal)
		answer.Set("error_description", "synthetic")
	} else {
		answer.Set("code", s.issueCode(q.Get("code_challenge"), q.Get("redirect_uri")))
	}
	s.mu.Unlock()
	back.RawQuery = answer.Encode()
	return httpserver.Response{Status: 302, Header: map[string]string{"Location": back.String()}}
}

func (s *Server) redirectAllowed(redirect string) bool {
	if s.cfg.Redirect != "" {
		return redirect == s.cfg.Redirect
	}
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func (s *Server) token(body []byte) httpserver.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if len(s.scripted) > 0 {
		answer := s.scripted[0]
		s.scripted = s.scripted[1:]
		return answer
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return refusal("invalid_request")
	}
	s.scopes = append(s.scopes, form.Get("scope"))
	if form.Get("client_id") != s.cfg.ClientID || form.Has("client_secret") {
		return refusal("invalid_client")
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		g, ok := s.codes[form.Get("code")]
		delete(s.codes, form.Get("code"))
		if !ok || form.Get("code_verifier") == "" || challenge(form.Get("code_verifier")) != g.challenge ||
			form.Get("redirect_uri") != g.redirect {
			return refusal("invalid_grant")
		}
		return s.issue(form.Get("scope"))
	case "refresh_token":
		refresh := form.Get("refresh_token")
		if !s.refreshTokens[refresh] || s.revoked[refresh] {
			return refusal("invalid_grant")
		}
		return s.issue(form.Get("scope"))
	}
	return refusal("unsupported_grant_type")
}

func (s *Server) issue(scope string) httpserver.Response {
	s.counter++
	access := fmt.Sprintf("access-%d", s.counter)
	refresh := fmt.Sprintf("refresh-%d", s.counter)
	s.issued = append(s.issued, access)
	if s.cfg.OnIssue != nil {
		s.cfg.OnIssue(access, scope)
	}
	s.refreshTokens[refresh] = true
	claims, _ := json.Marshal(map[string]string{"preferred_username": s.cfg.Address, "name": s.cfg.Name, "tid": s.cfg.Tenant})
	idToken := b64url([]byte(`{"alg":"none"}`)) + "." + b64url(claims) + ".c2ln"
	body, _ := json.Marshal(map[string]any{
		"token_type": "Bearer", "access_token": access, "refresh_token": refresh,
		"expires_in": s.expiresIn, "id_token": idToken, "scope": "https://mail.example.org/all",
	})
	return httpserver.Response{Status: 200, Body: body, Header: map[string]string{"Content-Type": "application/json"}}
}

// refusal is an RFC 6749 error answer whose description echoes nothing secret.
func refusal(code string) httpserver.Response {
	return httpserver.JSON(400, fmt.Sprintf(`{"error":%q,"error_description":"synthetic"}`, code))
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return b64url(sum[:])
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
