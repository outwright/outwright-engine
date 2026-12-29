// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package oauthserver is an OAuth 2.0 authorization server on 127.0.0.1 for tests, a port of
// Sources/OutwrightFakes/FakeOAuthServer. It checks PKCE (S256), the client id and the redirect
// URI, refuses a client secret, rotates refresh tokens and issues synthetic, unsigned id tokens.
// On request it also serves its metadata (RFC 8414), registers clients (RFC 7591), takes a client
// id that is a Client ID Metadata Document's URL, and names the user in its token answers.
//
// Its authorize endpoint shows no page: it redirects at once to the request's redirect URI with
// a code for the request's challenge and its state, as a browser whose owner said yes would come
// back. A test can also ask IssueCode for the code directly.
package oauthserver

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	// Issuer serves the server's metadata (RFC 8414) at its well-known address and puts its issuer
	// in every authorization response (RFC 9207). Registration and ClientDocuments serve the
	// metadata too.
	Issuer bool
	// Registration offers open dynamic registration (RFC 7591): a public client registered there
	// may sign in.
	Registration bool
	// RegistrationNotRouted names the registration endpoint in the metadata while the endpoint
	// answers 404, as behind a gateway that does not route it.
	RegistrationNotRouted bool
	// ClientDocuments takes a client id that is the https (or loopback http) URL of a Client ID
	// Metadata Document: the server fetches it at the authorize request.
	ClientDocuments bool
	// Username, when set, is the token answer's username.
	Username string
	// Rotate lets a refresh token go once it has been used: only the new one works after.
	Rotate bool
	// Grant, when set, is the token answer's scope for the scope asked (the owner turning a scope
	// down on the consent page gives less); unset, the answer's scope is a fixed one.
	Grant func(asked string) string
	// DeviceGrant offers the device authorization grant (RFC 8628) in the metadata and at
	// /oauth2/device: a code is pending until ApproveDevice, DenyDevice or ExpireDevice settles it.
	DeviceGrant bool
}

// Server is a running fake authorization server.
type Server struct {
	cfg Config
	// URL is the server's base, http://127.0.0.1:port.
	URL string
	// Authorize and Token are its endpoints.
	Authorize, Token string

	mu        sync.Mutex
	issued    []string
	requests  int
	scopes    []string
	expiresIn int
	codes     map[string]grant
	// refreshTokens are the refresh tokens that work, each with the client it was issued to.
	refreshTokens map[string]string
	revoked       map[string]bool
	scripted      []httpserver.Response
	authorizeErr  string
	authorizeDesc string
	counter       int
	registered    []string
	documents     []string
	accepted      map[string]bool
	// moved: the token endpoint is at movedToken, and its old address answers 404.
	moved bool
	// devices is each device code issued with its state ("pending", "approved", "denied",
	// "expired") and the scope and client it was asked for; slowDown answers the next poll so.
	devices  map[string]*deviceGrant
	slowDown bool
	polls    int
}

// deviceGrant is a device code issued, what it was asked for, and how it stands.
type deviceGrant struct{ state, scope, client string }

// DeviceUserCode is the user code every device code is issued with.
const DeviceUserCode = "WDJB-MJHT"

// DeviceVerification is the page a device code is approved on.
func (s *Server) DeviceVerification() string { return s.URL + "/device" }

// ApproveDevice approves every pending device code, as the owner on the page.
func (s *Server) ApproveDevice() { s.settleDevices("approved") }

// DenyDevice denies every pending device code.
func (s *Server) DenyDevice() { s.settleDevices("denied") }

// ExpireDevice lets every pending device code run out.
func (s *Server) ExpireDevice() { s.settleDevices("expired") }

// SlowDown answers the next poll with slow_down.
func (s *Server) SlowDown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slowDown = true
}

// DevicePolls is how many polls of a device code came.
func (s *Server) DevicePolls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polls
}

func (s *Server) settleDevices(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if d.state == "pending" {
			d.state = state
		}
	}
}

// device issues a device code (RFC 8628 section 3.2) to a client this server knows.
func (s *Server) device(body []byte) httpserver.Response {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return refusal("invalid_request")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.accepted[form.Get("client_id")] {
		return refusal("invalid_client")
	}
	s.counter++
	code := fmt.Sprintf("device-%d", s.counter)
	s.devices[code] = &deviceGrant{state: "pending", scope: form.Get("scope"), client: form.Get("client_id")}
	answer, _ := json.Marshal(map[string]any{
		"device_code": code, "user_code": DeviceUserCode, "verification_uri": s.URL + "/device",
		"verification_uri_complete": s.URL + "/device?user_code=" + DeviceUserCode, "expires_in": 600, "interval": 5,
	})
	return httpserver.Response{Status: 200, Body: answer, Header: map[string]string{"Content-Type": "application/json"}}
}

// pollDevice answers a token request for a device code, with s.mu held.
func (s *Server) pollDevice(form url.Values) httpserver.Response {
	s.polls++
	d, ok := s.devices[form.Get("device_code")]
	if !ok || d.client != form.Get("client_id") {
		return refusal("invalid_grant")
	}
	if s.slowDown {
		s.slowDown = false
		return refusal("slow_down")
	}
	switch d.state {
	case "approved":
		delete(s.devices, form.Get("device_code"))
		return s.issue(d.scope, d.client)
	case "denied":
		return refusal("access_denied")
	case "expired":
		return refusal("expired_token")
	}
	return refusal("authorization_pending")
}

// movedToken is the token endpoint's path once MoveToken moved it.
const movedToken = "/oauth2/token-moved"

// MoveToken moves the token endpoint, as a server whose endpoints changed: its metadata names the
// new one, and the old one (Token) answers 404.
func (s *Server) MoveToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.moved = true
}

// tokenPath is the token endpoint's path now.
func (s *Server) tokenPath() (path, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moved {
		return movedToken, s.URL + movedToken
	}
	return "/oauth2/token", s.Token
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
	s := &Server{cfg: c, expiresIn: 3600, codes: map[string]grant{}, refreshTokens: map[string]string{}, revoked: map[string]bool{},
		accepted: map[string]bool{c.ClientID: true}, devices: map[string]*deviceGrant{}}
	h := httpserver.Start(t, s.handle)
	s.URL = h.URL
	s.Authorize = h.URL + "/oauth2/authorize"
	s.Token = h.URL + "/oauth2/token"
	return s
}

// ClientID is the registered client id.
func (s *Server) ClientID() string { return s.cfg.ClientID }

// Issuer is the server's issuer identifier, its base URL.
func (s *Server) Issuer() string { return s.URL }

// Registration is the server's registration endpoint.
func (s *Server) Registration() string { return s.URL + "/oauth2/register" }

// Registered is every client id given by dynamic registration, oldest first.
func (s *Server) Registered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.registered)
}

// DocumentsFetched is the URL of every client document fetched, oldest first.
func (s *Server) DocumentsFetched() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.documents)
}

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
	s.authorizeErr, s.authorizeDesc = code, ""
}

// RefuseAuthorizeWith is RefuseAuthorize with the error description the provider gives (a
// Microsoft one begins with its AADSTS number).
func (s *Server) RefuseAuthorizeWith(code, description string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authorizeErr, s.authorizeDesc = code, description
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
	tokenAt, _ := s.tokenPath()
	offers := s.cfg.Issuer || s.cfg.Registration || s.cfg.RegistrationNotRouted || s.cfg.ClientDocuments || s.cfg.DeviceGrant
	switch {
	case r.Method == "GET" && path == "/oauth2/authorize":
		return s.authorize(query)
	case r.Method == "POST" && path == tokenAt:
		return s.token(r.Body)
	case r.Method == "GET" && path == "/.well-known/oauth-authorization-server" && offers:
		return s.metadata()
	case r.Method == "POST" && path == "/oauth2/register" && s.cfg.Registration:
		return s.register(r)
	case r.Method == "POST" && path == "/oauth2/device" && s.cfg.DeviceGrant:
		return s.device(r.Body)
	}
	return httpserver.Response{Status: 404}
}

// authorize redirects to the request's redirect URI with a code and the state, or the scripted
// error.
func (s *Server) authorize(query string) httpserver.Response {
	q, err := url.ParseQuery(query)
	if err != nil || !s.clientAllowed(q.Get("client_id"), q.Get("redirect_uri")) || q.Get("code_challenge") == "" ||
		q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" || !s.redirectAllowed(q.Get("redirect_uri")) {
		return httpserver.Response{Status: 400}
	}
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		return httpserver.Response{Status: 400}
	}
	s.mu.Lock()
	refusal, description := s.authorizeErr, cmp.Or(s.authorizeDesc, "synthetic")
	answer := url.Values{"state": {q.Get("state")}}
	if s.cfg.Issuer {
		answer.Set("iss", s.URL)
	}
	if refusal != "" {
		answer.Set("error", refusal)
		answer.Set("error_description", description)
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
	if !s.accepted[form.Get("client_id")] || form.Has("client_secret") {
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
		return s.issue(form.Get("scope"), form.Get("client_id"))
	case "refresh_token":
		refresh := form.Get("refresh_token")
		// A refresh token is bound to the client it was issued to (RFC 6749 section 6).
		if client, ok := s.refreshTokens[refresh]; !ok || client != form.Get("client_id") || s.revoked[refresh] {
			return refusal("invalid_grant")
		}
		if s.cfg.Rotate {
			delete(s.refreshTokens, refresh)
		}
		return s.issue(form.Get("scope"), form.Get("client_id"))
	case "urn:ietf:params:oauth:grant-type:device_code":
		if s.cfg.DeviceGrant {
			return s.pollDevice(form)
		}
	}
	return refusal("unsupported_grant_type")
}

func (s *Server) issue(scope, client string) httpserver.Response {
	s.counter++
	access := fmt.Sprintf("access-%d", s.counter)
	refresh := fmt.Sprintf("refresh-%d", s.counter)
	s.issued = append(s.issued, access)
	if s.cfg.OnIssue != nil {
		s.cfg.OnIssue(access, scope)
	}
	s.refreshTokens[refresh] = client
	claims, _ := json.Marshal(map[string]string{"preferred_username": s.cfg.Address, "name": s.cfg.Name, "tid": s.cfg.Tenant})
	idToken := b64url([]byte(`{"alg":"none"}`)) + "." + b64url(claims) + ".c2ln"
	answer := map[string]any{
		"token_type": "Bearer", "access_token": access, "refresh_token": refresh,
		"expires_in": s.expiresIn, "id_token": idToken, "scope": "https://mail.example.org/all",
	}
	if s.cfg.Grant != nil {
		answer["scope"] = s.cfg.Grant(scope)
	}
	if s.cfg.Username != "" {
		answer["username"] = s.cfg.Username
	}
	body, _ := json.Marshal(answer)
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

// metadata is the server's authorization server metadata (RFC 8414).
func (s *Server) metadata() httpserver.Response {
	_, token := s.tokenPath()
	doc := map[string]any{
		"issuer":                                s.URL,
		"authorization_endpoint":                s.Authorize,
		"token_endpoint":                        token,
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported": []string{"urn:ietf:params:oauth:scope:mail", "urn:ietf:params:oauth:scope:calendars",
			"urn:ietf:params:oauth:scope:contacts", "offline_access"},
		"authorization_response_iss_parameter_supported": s.cfg.Issuer,
	}
	if s.cfg.Registration || s.cfg.RegistrationNotRouted {
		doc["registration_endpoint"] = s.Registration()
	}
	if s.cfg.ClientDocuments {
		doc["client_id_metadata_document_supported"] = true
	}
	if s.cfg.DeviceGrant {
		doc["device_authorization_endpoint"] = s.URL + "/oauth2/device"
		doc["grant_types_supported"] = []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"}
	}
	body, _ := json.Marshal(doc)
	return httpserver.Response{Status: 200, Body: body, Header: map[string]string{"Content-Type": "application/json"}}
}

// register is open dynamic registration (RFC 7591) for a public client: no initial access token,
// no client secret, loopback redirects only, the authorization code grant.
func (s *Server) register(r httpserver.Request) httpserver.Response {
	if r.Header.Get("Authorization") != "" {
		return httpserver.JSON(401, `{"error":"invalid_token"}`)
	}
	var m struct {
		RedirectURIs []string `json:"redirect_uris"`
		GrantTypes   []string `json:"grant_types"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
		ClientName   string   `json:"client_name"`
	}
	readable := json.Unmarshal(r.Body, &m) == nil
	device := slices.Contains(m.GrantTypes, "urn:ietf:params:oauth:grant-type:device_code")
	if !readable || m.AuthMethod != "none" || (len(m.RedirectURIs) == 0 && !device) ||
		!(slices.Contains(m.GrantTypes, "authorization_code") || device) || m.ClientName == "" {
		return httpserver.JSON(400, `{"error":"invalid_client_metadata"}`)
	}
	for _, redirect := range m.RedirectURIs {
		if !s.redirectAllowed(redirect) {
			return httpserver.JSON(400, `{"error":"invalid_redirect_uri"}`)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	id := fmt.Sprintf("registered-%d", s.counter)
	s.registered = append(s.registered, id)
	s.accepted[id] = true
	body, _ := json.Marshal(map[string]any{
		"client_id": id, "client_id_issued_at": time.Now().Unix(), "redirect_uris": m.RedirectURIs,
		"grant_types": m.GrantTypes, "token_endpoint_auth_method": "none",
	})
	return httpserver.Response{Status: 201, Body: body, Header: map[string]string{"Content-Type": "application/json"}}
}

// clientAllowed is whether an authorize request's client id is one this server knows, fetching
// it first when it is a client document's URL and the server takes those.
func (s *Server) clientAllowed(id, redirect string) bool {
	s.mu.Lock()
	known := s.accepted[id] && !slices.Contains(s.documents, id)
	s.mu.Unlock()
	if known {
		return true
	}
	if !s.cfg.ClientDocuments {
		return false
	}
	return s.fetchDocument(id, redirect)
}

// fetchDocument fetches the Client ID Metadata Document at id and takes it when it names itself
// and the request's redirect (a loopback redirect matches on any port).
func (s *Server) fetchDocument(id, redirect string) bool {
	u, err := url.Parse(id)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	hc := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Get(id)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	s.mu.Lock()
	s.documents = append(s.documents, id)
	s.mu.Unlock()
	var doc struct {
		ClientID     string   `json:"client_id"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err != nil || resp.StatusCode != 200 || json.Unmarshal(body, &doc) != nil || doc.ClientID != id {
		return false
	}
	matches := slices.ContainsFunc(doc.RedirectURIs, func(r string) bool { return sameLoopback(r, redirect) })
	if matches {
		s.mu.Lock()
		s.accepted[id] = true
		s.mu.Unlock()
	}
	return matches
}

// sameLoopback is whether a registered redirect matches the one sent: the same, or both loopback
// http with the same path, whatever the port (RFC 8252 section 7.3).
func sameLoopback(registered, sent string) bool {
	if registered == sent {
		return true
	}
	a, errA := url.Parse(registered)
	b, errB := url.Parse(sent)
	return errA == nil && errB == nil && a.Scheme == "http" && b.Scheme == "http" &&
		a.Hostname() == b.Hostname() && net.ParseIP(a.Hostname()).IsLoopback() && a.EscapedPath() == b.EscapedPath()
}
