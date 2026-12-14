// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
)

// The scopes as the tests' provider asks for them: example.org resources, one consent for both.
var (
	mailScopes  = []string{"offline_access", "openid", "email", "https://mail.example.org/all"}
	graphScopes = []string{"offline_access", "https://graph.example.org/all"}
)

const testClientID = "11111111-2222-3333-4444-555555555555"

// client is a provider's registration as the tests make it, with a prompt as an extra.
func client(authorize, token string) oauth.Client {
	return oauth.Client{
		Authorize: authorize, Token: token, ClientID: testClientID, Redirect: "http://127.0.0.1:4711/",
		Scopes: append(slices.Clone(mailScopes), "https://graph.example.org/all"),
		Extras: url.Values{"prompt": {"select_account"}},
	}
}

func offline() oauth.Client {
	return client("https://login.example.org/oauth2/authorize", "https://login.example.org/oauth2/token")
}

// withServer is a fake server and a client of it.
func withServer(t *testing.T) (*oauthserver.Server, oauth.Client) {
	t.Helper()
	s := oauthserver.Start(t, oauthserver.Config{ClientID: testClientID})
	return s, client(s.Authorize, s.Token)
}

func query(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// signIn signs in against the fake: a request, the code the fake issues for its challenge, the
// exchange.
func signIn(t *testing.T, s *oauthserver.Server, c oauth.Client) oauth.Tokens {
	t.Helper()
	r := oauth.NewRequest()
	challenge := query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("code_challenge")
	code := s.IssueCode(challenge, c.Redirect)
	tokens, err := c.Exchange(context.Background(), code, r.Verifier, mailScopes)
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

func kindOf(err error) oauth.Kind {
	var e *oauth.Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// The authorize URL asks for what the registration's consent covers.
func TestTheAuthorizeURLAsksForTheConfiguredScopes(t *testing.T) {
	c := offline()
	r := oauth.NewRequest()
	if got := query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("scope"); got != strings.Join(c.Scopes, " ") {
		t.Errorf("scope = %q", got)
	}
}

// The address the owner already typed goes along as a hint; without one, none is sent.
func TestTheAuthorizeURLCarriesTheAddressAsAHint(t *testing.T) {
	c := offline()
	r := oauth.NewRequest()
	if got := query(t, c.AuthorizeURL(r.State, r.Verifier, "jk@example.org")).Get("login_hint"); got != "jk@example.org" {
		t.Errorf("hint = %q", got)
	}
	for _, none := range []string{"", " "} {
		if q := query(t, c.AuthorizeURL(r.State, r.Verifier, none)); q.Has("login_hint") {
			t.Errorf("hint for %q: %q", none, q.Get("login_hint"))
		}
	}
}

func TestTheAuthorizeURLCarriesPKCEAndTheRegistration(t *testing.T) {
	c := offline()
	r := oauth.NewRequest()
	u, err := url.Parse(c.AuthorizeURL(r.State, r.Verifier, ""))
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "login.example.org" || u.Path != "/oauth2/authorize" {
		t.Errorf("url = %s", u.Redacted())
	}
	q := u.Query()
	sum := sha256.Sum256([]byte(r.Verifier))
	want := map[string]string{
		"client_id": testClientID, "response_type": "code", "redirect_uri": c.Redirect, "state": r.State,
		"prompt": "select_account", "code_challenge_method": "S256",
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]),
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if q.Has("client_secret") {
		t.Error("a client secret was sent")
	}
	// RFC 7636 §4.1: 43 to 128 unreserved characters.
	if n := len(r.Verifier); n < 43 || n > 128 {
		t.Errorf("verifier of %d characters", n)
	}
	for _, ch := range r.Verifier {
		if !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~", ch) {
			t.Fatalf("verifier has %q", ch)
		}
	}
	// 32 random bytes, base64url without padding.
	if len(r.State) != 43 {
		t.Errorf("state of %d characters", len(r.State))
	}
	other := oauth.NewRequest()
	if other.State == r.State || other.Verifier == r.Verifier {
		t.Error("two requests share a state or verifier")
	}
}

func TestARequestPrintsNeitherVerifierNorState(t *testing.T) {
	r := oauth.NewRequest()
	for _, text := range []string{fmt.Sprint(r), fmt.Sprintf("%v %+v %#v %s", r, r, r, r), fmt.Sprint(&r)} {
		if strings.Contains(text, r.Verifier) || strings.Contains(text, r.State) {
			t.Errorf("printed %q", text)
		}
	}
}

func TestTheRedirectGivesTheCode(t *testing.T) {
	r := oauth.NewRequest()
	code, err := oauth.Code(url.Values{"code": {"the-code"}, "state": {r.State}}, r.State)
	if err != nil || code != "the-code" {
		t.Fatalf("code %q, %v", code, err)
	}
}

func TestARedirectWithAWrongStateIsRefused(t *testing.T) {
	r := oauth.NewRequest()
	for _, q := range []url.Values{{"code": {"the-code"}, "state": {"someone-else"}}, {"code": {"the-code"}}} {
		if _, err := oauth.Code(q, r.State); !errors.Is(err, oauth.ErrWrongState) {
			t.Errorf("%v: %v", q, err)
		}
	}
	// An empty expected state matches nothing, not an empty one.
	if _, err := oauth.Code(url.Values{"code": {"c"}, "state": {""}}, ""); !errors.Is(err, oauth.ErrWrongState) {
		t.Errorf("empty state: %v", err)
	}
}

func TestARedirectWithAnErrorIsRefused(t *testing.T) {
	r := oauth.NewRequest()
	_, err := oauth.Code(url.Values{"error": {"access_denied"}, "error_description": {"The user said no"}, "state": {r.State}}, r.State)
	var e *oauth.Error
	if !errors.As(err, &e) || e.Kind != oauth.KindRefused || e.Code != "access_denied" {
		t.Errorf("denied: %v", err)
	}
	if strings.Contains(err.Error(), "said no") {
		t.Errorf("the server's text reached the error: %v", err)
	}
	if _, err := oauth.Code(url.Values{"state": {r.State}}, r.State); !errors.Is(err, oauth.ErrMalformed) {
		t.Errorf("no code: %v", err)
	}
	if _, err := oauth.Code(url.Values{"state": {r.State}, "code": {strings.Repeat("c", 8*1024+1)}}, r.State); !errors.Is(err, oauth.ErrMalformed) {
		t.Errorf("a code too long: %v", err)
	}
}

func TestTheExchangeReadsTokensAndIdentity(t *testing.T) {
	s, c := withServer(t)
	before := time.Now()
	tokens := signIn(t, s, c)
	issued := s.Issued()
	if len(issued) != 1 || tokens.Access.Reveal() != issued[0] || tokens.Refresh.IsZero() {
		t.Fatalf("tokens: issued %d", len(issued))
	}
	if tokens.Expires.Before(before.Add(3500*time.Second)) || tokens.Expires.After(time.Now().Add(3700*time.Second)) {
		t.Errorf("expires %v", tokens.Expires)
	}
	want := oauth.Identity{Address: "jk@example.org", Name: "G Ekström", Tenant: "tenant-1"}
	if tokens.Identity == nil || *tokens.Identity != want {
		t.Errorf("identity = %+v", tokens.Identity)
	}
}

func TestAnExchangeWithAWrongVerifierIsInvalidGrant(t *testing.T) {
	s, c := withServer(t)
	r := oauth.NewRequest()
	code := s.IssueCode(query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("code_challenge"), c.Redirect)
	if _, err := c.Exchange(context.Background(), code, oauth.NewRequest().Verifier, mailScopes); !errors.Is(err, oauth.ErrInvalidGrant) {
		t.Fatalf("err = %v", err)
	}
}

// A token is for one resource: each refresh asks for that resource's scopes only.
func TestARefreshSendsTheResourcesScopes(t *testing.T) {
	s, c := withServer(t)
	tokens := signIn(t, s, c)
	rotated, err := c.Refresh(context.Background(), tokens.Refresh, graphScopes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Refresh(context.Background(), rotated.Refresh, mailScopes); err != nil {
		t.Fatal(err)
	}
	mail, graph := strings.Join(mailScopes, " "), strings.Join(graphScopes, " ")
	if got := s.Scopes(); !slices.Equal(got, []string{mail, graph, mail}) {
		t.Errorf("scopes = %q", got)
	}
}

func TestARefreshRotatesTheRefreshToken(t *testing.T) {
	s, c := withServer(t)
	first := signIn(t, s, c)
	second, err := c.Refresh(context.Background(), first.Refresh, mailScopes)
	if err != nil {
		t.Fatal(err)
	}
	issued := s.Issued()
	if second.Access.Reveal() == first.Access.Reveal() || second.Access.Reveal() != issued[len(issued)-1] {
		t.Error("no new access token")
	}
	if second.Refresh.IsZero() || second.Refresh.Reveal() == first.Refresh.Reveal() {
		t.Fatal("the refresh token was not rotated")
	}
	// The rotated one works in turn.
	if _, err := c.Refresh(context.Background(), second.Refresh, mailScopes); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Issued()); n != 3 {
		t.Errorf("%d issued", n)
	}
}

func TestARevokedRefreshIsInvalidGrant(t *testing.T) {
	s, c := withServer(t)
	tokens := signIn(t, s, c)
	s.Revoke(tokens.Refresh.Reveal())
	for _, r := range []model.Secret{tokens.Refresh, model.NewSecret("never-issued")} {
		if _, err := c.Refresh(context.Background(), r, mailScopes); !errors.Is(err, oauth.ErrInvalidGrant) {
			t.Errorf("err = %v", err)
		}
	}
}

func TestScriptedAnswersAreTypedErrors(t *testing.T) {
	s, c := withServer(t)
	// A 503 as the client sees it when its HTTP client did not wait it out.
	c.HTTP = &http.Client{}
	s.Script(
		httpserver.JSON(400, `{"error":"invalid_scope","error_description":"no"}`),
		httpserver.JSON(503, "busy"),
		httpserver.JSON(200, "not json"),
		httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer","expires_in":60,"id_token":"only.two"}`),
		httpserver.JSON(200, `{"token_type":"Bearer","expires_in":60}`),
		httpserver.JSON(200, `{"access_token":"a","token_type":"MAC","expires_in":60}`),
		httpserver.JSON(400, `{"error":"something_of_its_own"}`),
	)
	r := model.NewSecret("r")
	ctx := context.Background()
	_, err := c.Refresh(ctx, r, mailScopes)
	var e *oauth.Error
	if !errors.As(err, &e) || e.Kind != oauth.KindRefused || e.Code != "invalid_scope" {
		t.Errorf("refused: %v", err)
	}
	if _, err := c.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Kind != oauth.KindHTTP || e.Status != 503 {
		t.Errorf("503: %v", err)
	}
	for i := range 4 {
		if _, err := c.Refresh(ctx, r, mailScopes); !errors.Is(err, oauth.ErrMalformed) {
			t.Errorf("malformed %d: %v", i, err)
		}
	}
	if _, err := c.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Code != "other" {
		t.Errorf("an unknown code: %v", err)
	}
}

func TestPlainHTTPGoesOnlyToLoopback(t *testing.T) {
	c := client("http://login.example.org/oauth2/authorize", "http://login.example.org/oauth2/token")
	sent := false
	c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		sent = true
		return nil, errors.New("no network here")
	})}
	if _, err := c.Refresh(context.Background(), model.NewSecret("r"), mailScopes); kindOf(err) != oauth.KindTransport || sent {
		t.Fatalf("err = %v, sent %v", err, sent)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestATokenAnswerOver64KiBIsMalformed(t *testing.T) {
	s, c := withServer(t)
	s.Script(httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer","expires_in":60,"pad":"`+strings.Repeat("x", 70*1024)+`"}`))
	if _, err := c.Refresh(context.Background(), model.NewSecret("r"), mailScopes); !errors.Is(err, oauth.ErrMalformed) {
		t.Fatalf("err = %v", err)
	}
}

// The token endpoint is never redirected to somewhere else with the refresh token.
func TestATokenEndpointRedirectIsNotFollowed(t *testing.T) {
	s, c := withServer(t)
	s.Script(httpserver.Response{Status: 307, Header: map[string]string{"Location": s.URL + "/oauth2/token"}})
	if _, err := c.Refresh(context.Background(), model.NewSecret("r"), mailScopes); kindOf(err) != oauth.KindHTTP {
		t.Fatalf("err = %v", err)
	}
	if s.Requests() != 1 {
		t.Errorf("%d requests", s.Requests())
	}
}

func TestErrorsNeverCarrySecrets(t *testing.T) {
	s, c := withServer(t)
	ctx := context.Background()
	r := oauth.NewRequest()
	code := s.IssueCode(query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("code_challenge"), c.Redirect)
	wrong := oauth.NewRequest().Verifier
	var errs []error
	_, err := c.Exchange(ctx, code, wrong, mailScopes)
	errs = append(errs, err)
	tokens := signIn(t, s, c)
	s.Revoke(tokens.Refresh.Reveal())
	_, err = c.Refresh(ctx, tokens.Refresh, mailScopes)
	errs = append(errs, err)
	// A server that echoes the secrets in its error code and description.
	s.Script(httpserver.JSON(400, fmt.Sprintf(`{"error":%q,"error_description":"%s %s"}`, tokens.Refresh.Reveal(), code, wrong)))
	_, err = c.Refresh(ctx, tokens.Refresh, mailScopes)
	errs = append(errs, err)
	secrets := []string{code, wrong, r.Verifier, tokens.Refresh.Reveal(), tokens.Access.Reveal()}
	for _, err := range errs {
		if err == nil {
			t.Fatal("no error")
		}
		for _, text := range []string{err.Error(), fmt.Sprintf("%+v %#v", err, err)} {
			for _, secret := range secrets {
				if strings.Contains(text, secret) {
					t.Errorf("%q carries a secret", text)
				}
			}
		}
	}
	printed := fmt.Sprintf("%v %+v %#v", tokens, tokens, tokens)
	if strings.Contains(printed, tokens.Access.Reveal()) || strings.Contains(printed, tokens.Refresh.Reveal()) {
		t.Errorf("tokens printed: %s", printed)
	}
}
