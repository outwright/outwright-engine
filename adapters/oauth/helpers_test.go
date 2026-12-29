// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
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
	code := s.IssueCode(query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("code_challenge"), c.Redirect)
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

// visit is the browser coming back to the redirect with q; the page's status, or an error when
// nothing listens.
func visit(redirect string, q url.Values) (int, error) {
	u, err := url.Parse(redirect)
	if err != nil {
		return 0, err
	}
	u.RawQuery = q.Encode()
	resp, err := http.Get(u.String())
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func listen(t *testing.T, state string, o oauth.LoopbackOptions) (string, func(context.Context) (string, error)) {
	t.Helper()
	redirect, wait, err := oauth.Loopback(context.Background(), state, o)
	if err != nil {
		t.Fatal(err)
	}
	return redirect, wait
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// resourceServer is a JMAP server whose session URL answers 401 with challenge, and whose other
// paths are the documents in docs (each a function of the server's base URL, so it can name
// itself); its session URL is returned too.
func resourceServer(t *testing.T, challenge string, docs map[string]func(base string) string) string {
	t.Helper()
	var base string
	s := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		if r.Path == "/jmap/session" {
			return httpserver.Response{Status: 401, Header: map[string]string{"WWW-Authenticate": strings.ReplaceAll(challenge, "BASE", base)}}
		}
		if doc, ok := docs[r.Path]; ok {
			return httpserver.JSON(200, doc(base))
		}
		return httpserver.Response{Status: 404}
	})
	base = s.URL
	return s.URL + "/jmap/session"
}

func resourceDoc(resource string, issuers ...string) string {
	q := make([]string, 0, len(issuers))
	for _, s := range issuers {
		q = append(q, fmt.Sprintf("%q", s))
	}
	return fmt.Sprintf(`{"resource":%q,"authorization_servers":[%s]}`, resource, strings.Join(q, ","))
}

// roundTrip is a transport that is a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
