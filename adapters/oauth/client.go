// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// Client is a provider's OAuth registration and endpoints: where to sign in, where the answer
// comes back, and what to ask for. The provider supplies it; nothing here names one.
type Client struct {
	// Authorize and Token are the authorization server's endpoints.
	Authorize, Token string
	ClientID         string
	// Redirect is the redirect URI the answer comes back to: the loopback listener's, for a
	// sign-in in the browser.
	Redirect string
	// Scopes is what the sign-in asks the owner to allow.
	Scopes []string
	// Resources are where the token may go (RFC 8707): each is one resource parameter on the
	// authorize and token requests.
	Resources []string
	// Prompt is the authorize request's prompt parameter (such as "consent"); "" sends none.
	Prompt string
	// Extras are more query items for the authorize URL (such as a prompt).
	Extras url.Values
	// HTTP is the client token requests go with; nil is a bounded one of this package's that
	// follows no redirect.
	HTTP *http.Client
	// Limits are the bounds on what a token answer may hold; a zero field is the usual one. Only
	// tests set them, to cross a bound with little data.
	Limits Limits
	// Now is the clock a token's expiry counts from; nil is the system's. Only tests set it.
	Now func() time.Time
}

// Limits bound a token answer: its size, its id token's claims, and the scopes read from it.
type Limits struct {
	Answer, IDClaims, Scopes int
}

// maxCode bounds an authorization code.
const maxCode = 8 << 10

// AuthorizeURL is the authorize URL for a sign-in with this state and verifier (its S256
// challenge goes, never the verifier); loginHint, the address the owner already gave, is filled
// in on the sign-in page. "" when Authorize is not a URL.
func (c Client) AuthorizeURL(state, verifier, loginHint string) string {
	u, err := url.Parse(c.Authorize)
	if err != nil || u.Host == "" {
		return ""
	}
	q := u.Query()
	for k, vs := range c.Extras {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	if c.Prompt != "" {
		q.Set("prompt", c.Prompt)
	}
	for _, r := range c.Resources {
		q.Add("resource", r)
	}
	q.Set("client_id", c.ClientID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", c.Redirect)
	q.Set("response_mode", "query")
	q.Set("scope", strings.Join(c.Scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	if hint := strings.TrimSpace(loginHint); hint != "" {
		q.Set("login_hint", hint)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Code is the authorization code in a redirect's query, once its state is the expected one (an
// empty expected state matches nothing).
func Code(q url.Values, state string) (string, error) {
	if state == "" || !q.Has("state") || q.Get("state") != state {
		return "", fail(KindWrongState)
	}
	if q.Has("error") {
		return "", refusal(q.Get("error"), q.Get("error_description"))
	}
	code := q.Get("code")
	if code == "" || len(code) > maxCode {
		return "", fail(KindMalformed)
	}
	return code, nil
}

// IssuerCheck is what an authorization response's iss must be (RFC 9207): the zero value checks
// nothing.
type IssuerCheck struct {
	// Issuer is the authorization server's issuer; an iss present must be it exactly.
	Issuer string
	// Required refuses a response without iss: the server's metadata says it always sends one.
	Required bool
}

// IssuedCode is Code for a response that must come from the issuer check names: a response from
// another (an error included), or one without iss where it is required, is refused.
func IssuedCode(q url.Values, state string, check IssuerCheck) (string, error) {
	if state == "" || !q.Has("state") || q.Get("state") != state {
		return "", fail(KindWrongState)
	}
	if check.Issuer != "" {
		if (q.Has("iss") && q.Get("iss") != check.Issuer) || (!q.Has("iss") && check.Required) {
			return "", &Error{Kind: KindRefused, Code: "other"}
		}
	}
	return Code(q, state)
}

// Exchange redeems an authorization code for a token for scopes (RFC 6749 section 4.1.3, RFC
// 7636 section 4.5).
func (c Client) Exchange(ctx context.Context, code, verifier string, scopes []string) (Tokens, error) {
	return c.token(ctx, c.withResources(url.Values{
		"client_id":     {c.ClientID},
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.Redirect},
		"code_verifier": {verifier},
		"scope":         {strings.Join(scopes, " ")},
	}))
}

// Refresh is new tokens for a refresh token (RFC 6749 section 6), for scopes: one resource's. A
// provider may rotate the refresh token; keep the one that comes back. ErrInvalidGrant means sign
// in again.
func (c Client) Refresh(ctx context.Context, refresh model.Secret, scopes []string) (Tokens, error) {
	return c.token(ctx, c.withResources(url.Values{
		"client_id":     {c.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh.Reveal()},
		"scope":         {strings.Join(scopes, " ")},
	}))
}

// withResources is form with the client's resources (RFC 8707 section 2.2).
func (c Client) withResources(form url.Values) url.Values {
	if len(c.Resources) > 0 {
		form["resource"] = slices.Clone(c.Resources)
	}
	return form
}

func (c Client) token(ctx context.Context, form url.Values) (Tokens, error) {
	endpoint, err := url.Parse(c.Token)
	if err != nil || !secure(endpoint) {
		return Tokens{}, fail(KindTransport)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, fail(KindTransport)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	hc := defaultHTTP()
	if c.HTTP != nil {
		hc = httpx.NoRedirects(c.HTTP)
	}
	resp, err := hc.Do(req)
	if errors.Is(err, httpx.ErrNotSent) && ctx.Err() == nil {
		// Ended waiting out the endpoint's pause, never sent, the caller still waiting: the
		// endpoint asking to wait. A caller that ended keeps its context's error.
		return Tokens{}, &Error{Kind: KindHTTP, Status: http.StatusTooManyRequests}
	}
	if err != nil {
		return Tokens{}, transportErr(err)
	}
	defer resp.Body.Close()
	lim := c.Limits.withDefaults()
	var body bytes.Buffer
	if _, err := io.Copy(&body, io.LimitReader(resp.Body, int64(lim.Answer)+1)); err != nil {
		return Tokens{}, &Error{Kind: KindTransport, Err: cause(err)}
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	tokens, err := parseTokensWithin(body.Bytes(), resp.StatusCode, now(), lim)
	if err == nil && tokens.Scopes == nil {
		// An answer that names no scope granted what was asked for.
		tokens.Scopes = scopeList(form.Get("scope"), lim.Scopes)
	}
	return tokens, err
}

// cause is a transport error without the URL a *url.Error names.
// transportErr is a request that never got an answer: KindCertificate or KindUnknownHost when the
// server cannot be reached safely or does not exist, else KindTransport, each with its cause.
func transportErr(err error) *Error {
	err = cause(err)
	switch lineconn.SetupFault(err) {
	case lineconn.ErrCertificate:
		return &Error{Kind: KindCertificate, Err: err}
	case lineconn.ErrUnknownHost:
		return &Error{Kind: KindUnknownHost, Err: err}
	}
	return &Error{Kind: KindTransport, Err: err}
}

func cause(err error) error {
	if u, ok := err.(*url.Error); ok {
		return u.Err
	}
	return err
}

// secure is https, or plain http to this computer (the tests' fake).
func secure(u *url.URL) bool {
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Hostname() != ""
	case "http":
		return httpx.IsLoopback(u.Hostname())
	}
	return false
}

const timeout = 60 * time.Second

// defaultHTTP is a client with the system's trust, no proxy, no cookies and no redirect
// followed: a token request goes to the token endpoint and nowhere else.
var defaultHTTP = sync.OnceValue(func() *http.Client {
	return httpx.New(httpx.Config{Protocol: "oauth", Dial: timeout, Header: timeout, Total: 2 * timeout})
})
