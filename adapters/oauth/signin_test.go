// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/pauses"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestSignInAgainstTheFakeServer is a sign-in as the app makes it, against fake servers on
// loopback: discovery of the authorization server, the authorize URL, the loopback redirect, the
// code's exchange and the refreshes after it, and what is asked to wait.
func TestSignInAgainstTheFakeServer(t *testing.T) {
	ctx := context.Background()
	fake := oauthserver.Start(t, oauthserver.Config{ClientID: testClientID, Issuer: true, Registration: true})
	c := client(fake.Authorize, fake.Token)

	if !t.Run("discovery", func(t *testing.T) {
		// A challenge, among other schemes and quoting, names the resource's metadata.
		for _, challenge := range []string{
			`Basic realm="mail", Bearer realm="mail", resource_metadata="BASE/meta/jmap", error="invalid_token"`,
			`Negotiate abc==, bearer resource_metadata="BASE/meta/jmap"`,
		} {
			session := resourceServer(t, challenge, map[string]func(string) string{
				"/meta/jmap": func(b string) string { return resourceDoc(b+"/jmap/session", fake.Issuer()) }})
			m, err := oauth.ReadResourceMetadata(ctx, nil, session)
			if err != nil || m.Resource != session || !slices.Equal(m.AuthorizationServers, []string{fake.Issuer()}) {
				t.Fatalf("%s: %+v, %v", challenge, m, err)
			}
		}
		// Without the parameter, or with it under another scheme, the well-known address for the URL is read.
		for _, challenge := range []string{`Bearer realm="mail"`, `Basic resource_metadata="BASE/evil"`} {
			session := resourceServer(t, challenge, map[string]func(string) string{
				"/.well-known/oauth-protected-resource/jmap/session": func(b string) string { return resourceDoc(b+"/jmap/session", "https://auth.example.org") },
				"/evil": func(string) string { return resourceDoc("x", "https://evil.example.org") }})
			m, err := oauth.ReadResourceMetadata(ctx, nil, session)
			if err != nil || !slices.Equal(m.AuthorizationServers, []string{"https://auth.example.org"}) {
				t.Fatalf("%s: %+v, %v", challenge, m, err)
			}
		}
		// Metadata for another resource is no offer for this one.
		session := resourceServer(t, `Bearer resource_metadata="BASE/meta"`, map[string]func(string) string{
			"/meta": func(string) string {
				return resourceDoc("https://other.example.org/jmap/session", "https://auth.example.org")
			}})
		if _, err := oauth.ReadResourceMetadata(ctx, nil, session); !errors.Is(err, oauth.ErrNoOffer) {
			t.Errorf("another resource: %v", err)
		}

		m, err := oauth.ReadServerMetadata(ctx, nil, fake.Issuer())
		if err != nil || m.Issuer != fake.Issuer() || m.Authorize != fake.Authorize || m.Token != fake.Token || m.Registration != fake.Registration() ||
			!m.S256 || !m.IssuerInRedirect || m.ClientDocuments || !slices.Contains(m.Scopes, "urn:ietf:params:oauth:scope:mail") {
			t.Fatalf("server metadata: %+v, %v", m, err)
		}
		other := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
			if r.Path == "/.well-known/oauth-authorization-server" {
				return httpserver.JSON(200, `{"issuer":"https://other.example.org","authorization_endpoint":"https://other.example.org/a",`+
					`"token_endpoint":"https://other.example.org/t","code_challenge_methods_supported":["S256"]}`)
			}
			return httpserver.Response{Status: 404}
		})
		if _, err := oauth.ReadServerMetadata(ctx, nil, other.URL); !errors.Is(err, oauth.ErrNoOffer) {
			t.Errorf("another issuer: %v", err)
		}
		// A server serving only openid-configuration is read from there, its issuer's path kept.
		var base string
		oidc := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
			if r.Path == "/realms/mail/.well-known/openid-configuration" {
				return httpserver.JSON(200, fmt.Sprintf(`{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"code_challenge_methods_supported":["plain","S256"]}`,
					base+"/realms/mail", base+"/auth", base+"/token"))
			}
			return httpserver.Response{Status: 404}
		})
		base = oidc.URL
		if m, err := oauth.ReadServerMetadata(ctx, nil, oidc.URL+"/realms/mail"); err != nil || m.Issuer != oidc.URL+"/realms/mail" || m.Token != oidc.URL+"/token" || !m.S256 {
			t.Errorf("openid fallback: %+v, %v", m, err)
		}
		// A metadata address that redirects is no offer, and the redirect's target is never asked.
		var reached atomic.Int32
		elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
		t.Cleanup(elsewhere.Close)
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
		}))
		t.Cleanup(redirecting.Close)
		for _, h := range []*http.Client{nil, {}} {
			if _, err := oauth.ReadServerMetadata(ctx, h, redirecting.URL); !errors.Is(err, oauth.ErrNoOffer) {
				t.Errorf("server metadata: %v", err)
			}
			if _, err := oauth.ReadResourceMetadata(ctx, h, redirecting.URL+"/jmap"); !errors.Is(err, oauth.ErrNoOffer) {
				t.Errorf("resource metadata: %v", err)
			}
		}
		if reached.Load() != 0 {
			t.Errorf("the redirect's target was asked %d times", reached.Load())
		}
		// An OAUTHBEARER failure names the issuer's metadata; only a secure URL is taken.
		const want = "https://a.example.org/.well-known/openid-configuration"
		if got, ok := oauth.OpenIDConfiguration([]byte(`{"status":"invalid_token","openid-configuration":"` + want + `"}`)); !ok || got != want {
			t.Errorf("openid-configuration: %q, %v", got, ok)
		}
		for _, failure := range []string{`{"openid-configuration":"http://a.example.org/x"}`, `{"status":"invalid_token"}`, `{"openid-configuration":7}`, `not json`} {
			if got, ok := oauth.OpenIDConfiguration([]byte(failure)); ok {
				t.Errorf("%s: %q", failure, got)
			}
		}
		// Registration asks for a public client with the loopback redirect and no secret, and the id it
		// gives signs in; a refusal is typed, an answer with no id malformed.
		reg, err := oauth.Register(ctx, nil, fake.Registration(), []string{"urn:ietf:params:oauth:scope:mail"}, "http://127.0.0.1/")
		if err != nil || reg.ClientID == "" || !slices.Equal(fake.Registered(), []string{reg.ClientID}) {
			t.Fatalf("registered %q, %v, the server has %v", reg.ClientID, err, fake.Registered())
		}
		registered := c
		registered.ClientID = reg.ClientID
		signIn(t, fake, registered)
		for body, want := range map[string]error{`{"error":"invalid_redirect_uri","error_description":"no"}`: oauth.ErrRefused, `{"client_secret":"s"}`: oauth.ErrMalformed} {
			status := 400
			if want == oauth.ErrMalformed {
				status = 201
			}
			s := httpserver.Start(t, func(httpserver.Request) httpserver.Response { return httpserver.JSON(status, body) })
			if _, err := oauth.Register(ctx, nil, s.URL+"/register", nil, "http://127.0.0.1/"); !errors.Is(err, want) {
				t.Errorf("%s: %v", body, err)
			}
		}
		// A server that encodes the registration in the id it gives (Stalwart's swc1., up to 2048
		// bytes) is taken at that length.
		long := "swc1." + strings.Repeat("a", 2043)
		s := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
			return httpserver.JSON(201, `{"client_id":"`+long+`"}`)
		})
		if reg, err := oauth.Register(ctx, nil, s.URL+"/register", nil, "http://127.0.0.1/"); err != nil || reg.ClientID != long {
			t.Errorf("a client id of %d bytes: %v", len(long), err)
		}
	}) {
		return
	}

	if !t.Run("the authorize URL", func(t *testing.T) {
		r := oauth.NewRequest()
		u, err := url.Parse(c.AuthorizeURL(r.State, r.Verifier, "jk@example.org"))
		if err != nil || u.Host == "" || u.Path != "/oauth2/authorize" {
			t.Fatalf("url = %v %v", u, err)
		}
		q := u.Query()
		sum := sha256.Sum256([]byte(r.Verifier))
		for k, v := range map[string]string{
			"client_id": testClientID, "response_type": "code", "redirect_uri": c.Redirect, "state": r.State, "scope": strings.Join(c.Scopes, " "),
			"prompt": "select_account", "code_challenge_method": "S256", "code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "login_hint": "jk@example.org",
		} {
			if q.Get(k) != v {
				t.Errorf("%s = %q, want %q", k, q.Get(k), v)
			}
		}
		if q.Has("client_secret") || q.Has("code_verifier") {
			t.Error("a secret was sent")
		}
		for _, none := range []string{"", " "} {
			if q := query(t, c.AuthorizeURL(r.State, r.Verifier, none)); q.Has("login_hint") {
				t.Errorf("a hint for %q", none)
			}
		}
		if n := len(r.Verifier); n < 43 || n > 128 || len(r.State) != 43 || strings.Trim(r.Verifier, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~") != "" {
			t.Errorf("verifier of %d characters, state of %d", len(r.Verifier), len(r.State))
		}
		if other := oauth.NewRequest(); other.State == r.State || other.Verifier == r.Verifier {
			t.Error("two requests share a state or verifier")
		}
		for _, text := range []string{fmt.Sprint(r), fmt.Sprintf("%v %+v %#v %s", r, r, r, r), fmt.Sprint(&r)} {
			if strings.Contains(text, r.Verifier) || strings.Contains(text, r.State) {
				t.Errorf("printed %q", text)
			}
		}
		// Every resource goes as its own parameter, with the prompt.
		resources := []string{"https://jmap.example.org/", "imap.example.org"}
		withResources := c
		withResources.Resources, withResources.Prompt, withResources.Extras = resources, "consent", nil
		if q := query(t, withResources.AuthorizeURL(r.State, r.Verifier, "")); !slices.Equal(q["resource"], resources) || q.Get("prompt") != "consent" {
			t.Errorf("resources: %v", q)
		}
	}) {
		return
	}

	if !t.Run("the loopback redirect", func(t *testing.T) {
		redirect, waitFor := listen(t, "the-state", oauth.LoopbackOptions{})
		defer waitFor(canceled())
		u, err := url.Parse(redirect)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Port() == "0" || u.Path != "/" {
			t.Fatalf("redirect = %s", redirect)
		}
		// Nothing answers on this computer's own other addresses.
		ifaces, err := net.Interfaces()
		if err != nil {
			t.Fatal(err)
		}
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
					if conn, err := net.DialTimeout("tcp", net.JoinHostPort(ipn.IP.String(), u.Port()), wait.Limit); err == nil {
						conn.Close()
						t.Errorf("the listener answered on %s", ipn.IP)
					}
				}
			}
		}
		// Named localhost it comes back to localhost; another name is refused.
		named, namedWait := listen(t, "s", oauth.LoopbackOptions{Host: "localhost"})
		defer namedWait(canceled())
		if u, _ := url.Parse(named); u.Hostname() != "localhost" {
			t.Errorf("redirect = %s", named)
		}
		if _, _, err := oauth.Loopback(ctx, "s", oauth.LoopbackOptions{Host: "example.org"}); err == nil {
			t.Error("a redirect off this computer was made")
		}
		// Another path is not the redirect; a wrong state or none is refused and the wait goes on.
		if resp, err := http.Get(strings.TrimSuffix(redirect, "/") + "/favicon.ico"); err != nil || resp.StatusCode != 404 {
			t.Errorf("favicon: %v", err)
		} else {
			resp.Body.Close()
		}
		for _, state := range []string{"someone-else", ""} {
			if status, err := visit(redirect, url.Values{"code": {"stolen"}, "state": {state}}); err != nil || status != 400 {
				t.Fatalf("state %q: %d, %v", state, status, err)
			}
		}
		// The right one is taken once; a second while it is not yet collected is gone, and then none listens.
		if status, err := visit(redirect, url.Values{"code": {"first"}, "state": {"the-state"}}); err != nil || status != 200 {
			t.Fatalf("right state: %d, %v", status, err)
		}
		if status, err := visit(redirect, url.Values{"code": {"second"}, "state": {"the-state"}}); err != nil || status != http.StatusGone {
			t.Errorf("second: %d, %v", status, err)
		}
		if code, err := waitFor(ctx); err != nil || code != "first" {
			t.Fatalf("code %q, %v", code, err)
		}
		if _, err := visit(redirect, url.Values{"code": {"another"}, "state": {"the-state"}}); err == nil {
			t.Error("a redirect after the wait was answered")
		}

		// A denied sign-in, a redirect with no code, and a code too long are refused.
		for q, check := range map[string]func(error){
			"error=access_denied": func(err error) {
				var e *oauth.Error
				if !errors.As(err, &e) || e.Kind != oauth.KindRefused || e.Code != "access_denied" || strings.Contains(err.Error(), "said no") {
					t.Errorf("denied: %v", err)
				}
			},
			"": func(err error) {
				if !errors.Is(err, oauth.ErrMalformed) {
					t.Errorf("no code: %v", err)
				}
			},
			"code=" + strings.Repeat("c", 8<<10+1): func(err error) {
				if !errors.Is(err, oauth.ErrMalformed) {
					t.Errorf("a code too long: %v", err)
				}
			},
		} {
			values, _ := url.ParseQuery(q)
			values.Set("state", "the-state")
			values.Set("error_description", "The user said no")
			redirect, waitFor := listen(t, "the-state", oauth.LoopbackOptions{})
			if _, err := visit(redirect, values); err != nil {
				t.Fatal(err)
			}
			_, err := waitFor(ctx)
			check(err)
		}

		// Only wrong states until the wait runs out: timed out; so is no redirect at all, and the
		// listener is closed after.
		runOut := make(chan struct{})
		redirect, waitFor = listen(t, "the-state", oauth.LoopbackOptions{RunOut: runOut})
		if status, err := visit(redirect, url.Values{"code": {"stolen"}, "state": {"someone-else"}}); err != nil || status != 400 {
			t.Fatalf("wrong state: %d, %v", status, err)
		}
		close(runOut)
		if _, err := waitFor(wait.Context(t)); !errors.Is(err, oauth.ErrTimedOut) {
			t.Fatalf("only wrong states: %v", err)
		}
		if _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err == nil {
			t.Error("the listener stayed open after the timeout")
		}
		// A cancelled wait ends it, and the listener goes with the context it was opened under.
		redirect, waitFor = listen(t, "the-state", oauth.LoopbackOptions{})
		if _, err := waitFor(canceled()); !errors.Is(err, oauth.ErrCancelled) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled: %v", err)
		}
		if _, err := visit(redirect, url.Values{"code": {"c"}, "state": {"the-state"}}); err == nil {
			t.Error("the listener stayed open after a cancelled wait")
		}
		lctx, cancel := context.WithCancel(ctx)
		redirect, _, err = oauth.Loopback(lctx, "s", oauth.LoopbackOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		wait.Until(t, "the listener closes with its context", func() bool {
			resp, err := http.Get(redirect + "favicon.ico")
			if err != nil {
				return true
			}
			resp.Body.Close()
			return false
		})

		// The state is checked as the browser's redirect is, and the issuer when the server names it.
		r := oauth.NewRequest()
		if code, err := oauth.Code(url.Values{"code": {"the-code"}, "state": {r.State}}, r.State); err != nil || code != "the-code" {
			t.Errorf("code %q, %v", code, err)
		}
		for _, q := range []url.Values{{"code": {"c"}, "state": {"someone-else"}}, {"code": {"c"}}} {
			if _, err := oauth.Code(q, r.State); !errors.Is(err, oauth.ErrWrongState) {
				t.Errorf("%v: %v", q, err)
			}
		}
		if _, err := oauth.Code(url.Values{"code": {"c"}, "state": {""}}, ""); !errors.Is(err, oauth.ErrWrongState) {
			t.Errorf("empty state: %v", err)
		}
		const issuer = "https://a.example.org"
		for _, c := range []struct {
			q     url.Values
			check oauth.IssuerCheck
			ok    bool
		}{
			{url.Values{"iss": {"https://evil.example.org"}}, oauth.IssuerCheck{Issuer: issuer}, false},
			{url.Values{"iss": {"https://evil.example.org"}, "error": {"access_denied"}}, oauth.IssuerCheck{Issuer: issuer}, false},
			{url.Values{}, oauth.IssuerCheck{Issuer: issuer, Required: true}, false},
			{url.Values{"iss": {issuer}}, oauth.IssuerCheck{Issuer: issuer, Required: true}, true},
			{url.Values{}, oauth.IssuerCheck{Issuer: issuer}, true},
		} {
			c.q.Set("state", r.State)
			if !c.q.Has("error") {
				c.q.Set("code", "the-code")
			}
			code, err := oauth.IssuedCode(c.q, r.State, c.check)
			if c.ok != (err == nil && code == "the-code") || !c.ok && (kindOf(err) != oauth.KindRefused || code != "") {
				t.Errorf("%v: %q, %v", c.q, code, err)
			}
		}
		// Through the loopback against a server naming its issuer: another issuer expected is refused,
		// nothing redeemed.
		requests := fake.Requests()
		for _, expect := range []string{"https://other.example.org", fake.Issuer()} {
			req := oauth.NewRequest()
			redirect, waitFor := listen(t, req.State, oauth.LoopbackOptions{Issuer: oauth.IssuerCheck{Issuer: expect, Required: true}})
			viaFake := c
			viaFake.Redirect = redirect
			resp, err := http.Get(viaFake.AuthorizeURL(req.State, req.Verifier, ""))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			code, err := waitFor(ctx)
			if ours := expect == fake.Issuer(); ours != (err == nil && code != "") || !ours && kindOf(err) != oauth.KindRefused {
				t.Errorf("expecting %s: %q, %v", expect, code, err)
			}
		}
		if n := fake.Requests() - requests; n != 0 {
			t.Errorf("%d token requests", n)
		}
	}) {
		return
	}

	var tokens oauth.Tokens
	if !t.Run("the exchange", func(t *testing.T) {
		before := time.Now()
		tokens = signIn(t, fake, c)
		issued := fake.Issued()
		if len(issued) == 0 || tokens.Access.Reveal() != issued[len(issued)-1] || tokens.Refresh.IsZero() {
			t.Fatalf("tokens: issued %d", len(issued))
		}
		if tokens.Expires.Before(before.Add(3500*time.Second)) || tokens.Expires.After(time.Now().Add(3700*time.Second)) {
			t.Errorf("expires %v", tokens.Expires)
		}
		if want := (oauth.Identity{Address: "jk@example.org", Name: "G Ekström", Tenant: "tenant-1"}); tokens.Identity == nil || *tokens.Identity != want {
			t.Errorf("identity = %+v", tokens.Identity)
		}
		// A wrong verifier is invalid_grant.
		r := oauth.NewRequest()
		code := fake.IssueCode(query(t, c.AuthorizeURL(r.State, r.Verifier, "")).Get("code_challenge"), c.Redirect)
		wrong := oauth.NewRequest().Verifier
		if _, err := c.Exchange(ctx, code, wrong, mailScopes); !errors.Is(err, oauth.ErrInvalidGrant) {
			t.Fatalf("a wrong verifier: %v", err)
		}
		// The token answer's username is kept, and an answer without one leaves it empty.
		named := oauthserver.Start(t, oauthserver.Config{ClientID: testClientID, Username: "jo"})
		if got := signIn(t, named, client(named.Authorize, named.Token)).Username; got != "jo" || tokens.Username != "" {
			t.Errorf("username %q, without one %q", got, tokens.Username)
		}
		// No error and no printout carries a secret.
		fake.Script(httpserver.JSON(400, fmt.Sprintf(`{"error":%q,"error_description":"%s %s"}`, tokens.Refresh.Reveal(), code, wrong)))
		_, echoed := c.Refresh(ctx, tokens.Refresh, mailScopes)
		_, refusedGrant := c.Exchange(ctx, code, wrong, mailScopes)
		secrets := []string{code, wrong, r.Verifier, tokens.Refresh.Reveal(), tokens.Access.Reveal()}
		for _, err := range []error{echoed, refusedGrant} {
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
	}) {
		return
	}

	if !t.Run("the answer's contents are bounded and cleaned", func(t *testing.T) {
		answer := func(extra string) httpserver.Response {
			return httpserver.JSON(200, `{"access_token":"a","token_type":"Bearer",`+extra+`}`)
		}
		idToken := func(claims string) string {
			return `"id_token":"e30.` + base64.RawURLEncoding.EncodeToString([]byte(claims)) + `.c2ln"`
		}
		refresh := func(c oauth.Client, r httpserver.Response) (oauth.Tokens, error) {
			fake.Script(r)
			return c.Refresh(ctx, model.NewSecret("r"), mailScopes)
		}
		// Lifetimes are clamped to between none and a year, and read as a number or a string; they
		// count from the client's clock.
		then := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
		c.Now = func() time.Time { return then }
		for body, want := range map[string]time.Duration{`"expires_in":-9223372036854775808`: 0, `"expires_in":"90"`: 90 * time.Second, `"expires_in":1e308`: 365 * 24 * time.Hour} {
			if got, err := refresh(c, answer(body)); err != nil || !got.Expires.Equal(then.Add(want)) {
				t.Errorf("%s: expires %v, %v", body, got.Expires, err)
			}
		}
		// Identity: cleaned and capped, the tenant kept when no address, an email taken for the address.
		long := strings.Repeat("n", 300)
		got, err := refresh(c, answer(`"expires_in":60,`+idToken(`{"preferred_username":" jk@example.org\u0007 ","name":"`+long+`","tid":"t\r\n1"}`)))
		if err != nil || got.Identity == nil || got.Identity.Address != "jk@example.org" || len(got.Identity.Name) != 256 || got.Identity.Tenant != "t1" {
			t.Errorf("cleaned identity: %+v, %v", got.Identity, err)
		}
		if got, err := refresh(c, answer(`"expires_in":60,`+idToken(`{"name":"x"}`))); err != nil || got.Identity != nil {
			t.Errorf("no address: %+v, %v", got.Identity, err)
		}
		if got, err := refresh(c, answer(`"expires_in":60,`+idToken(`{"email":"jk@example.org"}`))); err != nil || got.Identity == nil || got.Identity.Address != "jk@example.org" {
			t.Errorf("email claim: %+v, %v", got.Identity, err)
		}
		if got, err := refresh(c, answer(`"expires_in":60,`+idToken(`{"tid":"t-1"}`))); err != nil || got.Identity == nil || got.Identity.Tenant != "t-1" || got.Identity.Address != "" {
			t.Errorf("a tenant and no address: %+v, %v", got.Identity, err)
		}
		// Scopes: the answer's own, else what was asked for; username cleaned.
		if got, err := refresh(c, answer(`"expires_in":60,"scope":"a b c d e"`)); err != nil || !slices.Equal(got.Scopes, []string{"a", "b", "c", "d", "e"}) {
			t.Errorf("answer scopes: %v, %v", got.Scopes, err)
		}
		if got, err := refresh(c, answer(`"expires_in":60`)); err != nil || !slices.Equal(got.Scopes, mailScopes) {
			t.Errorf("asked scopes: %v, %v", got.Scopes, err)
		}
		if got, err := refresh(c, answer(`"expires_in":60,"username":"jo\u0007 "`)); err != nil || got.Username != "jo" {
			t.Errorf("username %q, %v", got.Username, err)
		}
		// The limits: an answer, an id token's claims and the scopes read, each crossed by one.
		small := c
		small.Limits = oauth.Limits{Answer: 2 << 10, IDClaims: 1 << 10, Scopes: 3}
		if _, err := refresh(small, answer(`"expires_in":60,"pad":"`+strings.Repeat("x", 3<<10)+`"`)); !errors.Is(err, oauth.ErrMalformed) {
			t.Errorf("an answer over its limit: %v", err)
		}
		if _, err := refresh(small, answer(`"expires_in":60,`+idToken(`{"email":"jk@example.org","pad":"`+strings.Repeat("x", 1<<10)+`"}`))); !errors.Is(err, oauth.ErrMalformed) {
			t.Errorf("claims over their limit: %v", err)
		}
		if got, err := refresh(small, answer(`"expires_in":60,"scope":"a b c d e"`)); err != nil || !slices.Equal(got.Scopes, []string{"a", "b", "c"}) {
			t.Errorf("scopes over their limit: %v, %v", got.Scopes, err)
		}
		// Id tokens that are not ones are malformed.
		for _, id := range []string{"a.b.c", "a.!!!.c", "a..c", "a.b.c.d", "only.two"} {
			if _, err := refresh(c, answer(`"expires_in":60,"id_token":"`+id+`"`)); !errors.Is(err, oauth.ErrMalformed) {
				t.Errorf("id token %q: %v", id, err)
			}
		}
		// A rotated refresh token is kept whatever else the answer holds.
		for _, body := range []string{
			`"refresh_token":"rotated","expires_in":3600,"token_type":"MAC"`, `"refresh_token":"rotated"`,
			`"refresh_token":"rotated","expires_in":3600,"id_token":"not one"`,
		} {
			fake.Script(httpserver.JSON(200, `{"access_token":"a",`+body+`}`))
			got, err := c.Refresh(ctx, model.NewSecret("r"), mailScopes)
			if got.Refresh.Reveal() != "rotated" && oauth.RotatedRefresh(err).Reveal() != "rotated" {
				t.Errorf("%s: the rotated refresh token is lost (%v)", body, err)
			}
		}
	}) {
		return
	}

	if !t.Run("refreshing", func(t *testing.T) {
		fake.Script() // nothing left over from the steps before
		first := tokens
		mail, graph := strings.Join(mailScopes, " "), strings.Join(graphScopes, " ")
		before := len(fake.Scopes())
		rotated, err := c.Refresh(ctx, first.Refresh, graphScopes)
		if err != nil {
			t.Fatal(err)
		}
		again, err := c.Refresh(ctx, rotated.Refresh, mailScopes)
		if err != nil {
			t.Fatal(err)
		}
		if got := fake.Scopes()[before:]; !slices.Equal(got, []string{graph, mail}) {
			t.Errorf("scopes = %q", got)
		}
		if again.Access.Reveal() == first.Access.Reveal() || rotated.Refresh.IsZero() || rotated.Refresh.Reveal() == first.Refresh.Reveal() {
			t.Error("the refresh token was not rotated")
		}
		// A revoked or unknown one is invalid_grant.
		fake.Revoke(again.Refresh.Reveal())
		for _, r := range []model.Secret{again.Refresh, model.NewSecret("never-issued")} {
			if _, err := c.Refresh(ctx, r, mailScopes); !errors.Is(err, oauth.ErrInvalidGrant) {
				t.Errorf("err = %v", err)
			}
		}
		// Scripted answers are typed errors.
		bare := c
		bare.HTTP = &http.Client{}
		fake.Script(
			httpserver.JSON(400, `{"error":"invalid_scope","error_description":"no"}`),
			httpserver.JSON(503, "busy"),
			httpserver.JSON(200, "not json"),
			httpserver.JSON(200, `{"token_type":"Bearer","expires_in":60}`),
			httpserver.JSON(200, `{"access_token":"a","token_type":"MAC","expires_in":60}`),
			httpserver.JSON(400, `{"error":"something_of_its_own"}`),
		)
		r := model.NewSecret("r")
		var e *oauth.Error
		if _, err := bare.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Kind != oauth.KindRefused || e.Code != "invalid_scope" {
			t.Errorf("refused: %v", err)
		}
		if _, err := bare.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Kind != oauth.KindHTTP || e.Status != 503 {
			t.Errorf("503: %v", err)
		}
		for i := range 3 {
			if _, err := bare.Refresh(ctx, r, mailScopes); !errors.Is(err, oauth.ErrMalformed) {
				t.Errorf("malformed %d: %v", i, err)
			}
		}
		if _, err := bare.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Code != "other" {
			t.Errorf("an unknown code: %v", err)
		}
		// Of a provider's description only its reason number is kept.
		fake.Script(
			httpserver.JSON(400, `{"error":"unauthorized_client","error_description":"AADSTS700016: Application with identifier 'x' was not found in the directory"}`),
			httpserver.JSON(400, `{"error":"unauthorized_client","error_description":"AADSTS123456789 and AADSTS"}`),
			httpserver.JSON(400, `{"error":"unauthorized_client","error_description":"nothing numbered"}`),
		)
		for i, want := range []string{"AADSTS700016", "AADSTS1234567", ""} {
			if _, err := bare.Refresh(ctx, r, mailScopes); !errors.As(err, &e) || e.Code != "unauthorized_client" || e.Sub != want || strings.Contains(err.Error(), "directory") {
				t.Errorf("reason %d: %v, %+v", i, err, e)
			}
		}
		// The token endpoint is never redirected to with the refresh token, and plain HTTP goes only to loopback.
		before = fake.Requests()
		fake.Script(httpserver.Response{Status: 307, Header: map[string]string{"Location": fake.URL + "/oauth2/token"}})
		if _, err := c.Refresh(ctx, r, mailScopes); kindOf(err) != oauth.KindHTTP || fake.Requests() != before+1 {
			t.Errorf("a redirect: %v, %d requests", err, fake.Requests()-before)
		}
		sent := false
		for _, token := range []string{"http://login.example.org/oauth2/token", "http://127.0.0.1./token", "http://127.0.0.2/token"} {
			plain := client("https://login.example.org/authorize", token)
			plain.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				sent = true
				return nil, errors.New("no network here")
			})}
			_, err := plain.Refresh(ctx, r, mailScopes)
			if want := strings.Contains(token, "127.0.0.2"); sent != want || kindOf(err) != oauth.KindTransport {
				t.Errorf("%s: sent %v, %v", token, sent, err)
			}
			sent = false
		}
		// Resources go on the token requests too.
		resources := []string{"https://jmap.example.org/", "imap.example.org"}
		var mu sync.Mutex
		var forms []url.Values
		tokenServer := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
			form, _ := url.ParseQuery(string(r.Body))
			mu.Lock()
			defer mu.Unlock()
			forms = append(forms, form)
			return oauthserver.Answer("a", "r", 60)
		})
		scoped := client("https://login.example.org/authorize", tokenServer.URL+"/token")
		scoped.Resources = resources
		if _, err := scoped.Exchange(ctx, "code", "verifier", mailScopes); err != nil {
			t.Fatal(err)
		}
		if _, err := scoped.Refresh(ctx, r, mailScopes); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(forms) != 2 || !slices.Equal(forms[0]["resource"], resources) || !slices.Equal(forms[1]["resource"], resources) {
			t.Errorf("token requests: %v", forms)
		}
	}) {
		return
	}

	t.Run("what is not the network, and what is asked to wait", func(t *testing.T) {
		// A certificate that does not verify and a name that does not exist are the setup's, a refused
		// port the network's; no request goes to a server not verified.
		untrusted, reached := fakes.UntrustedHTTPS(t)
		for _, c := range []struct {
			name, host string
			want       error
		}{
			{"untrusted", untrusted, oauth.ErrCertificate},
			{"unknown host", fakes.UnknownHost, oauth.ErrUnknownHost},
			{"refused port", fakes.RefusedPort(t), oauth.ErrTransport},
		} {
			cl := oauth.Client{Token: "https://" + c.host + "/token", ClientID: "outwright", HTTP: httpx.New(httpx.Config{DialContext: fakes.Dial})}
			if _, err := cl.Refresh(ctx, model.NewSecret("refresh"), nil); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		if reached() != 0 {
			t.Error("the request went to a server not verified")
		}
		// A request that ended waiting out the endpoint's pause, never sent, is the endpoint asking to
		// wait; one cancelled in the pause is no throttle.
		never := func(cause error) oauth.Client {
			return oauth.Client{Token: "https://login.example.org/token", ClientID: "client", HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, cause)
			})}}
		}
		var e *oauth.Error
		if _, err := never(context.DeadlineExceeded).Refresh(ctx, model.NewSecret("r"), nil); !errors.As(err, &e) || e.Kind != oauth.KindHTTP || e.Status != http.StatusTooManyRequests {
			t.Errorf("never sent: %v", err)
		}
		if _, err := never(context.Canceled).Refresh(canceled(), model.NewSecret("r"), nil); !errors.As(err, &e) || e.Kind == oauth.KindHTTP {
			t.Errorf("cancelled in a pause: %v", err)
		}
		// An endpoint asking to wait is waited out and asked again, with no real time passing.
		patient := c
		patient.HTTP = httpx.New(httpx.Config{Protocol: "oauth", Waits: pauses.Skipped()})
		fresh := signIn(t, fake, c)
		before := fake.Requests()
		fake.Script(httpserver.Response{Status: 429, Header: map[string]string{"Retry-After": "30"}})
		if got, err := patient.Refresh(ctx, fresh.Refresh, mailScopes); err != nil || got.Access.IsZero() || fake.Requests() != before+2 {
			t.Errorf("a 429 waited out: %v, %d requests", err, fake.Requests()-before)
		}
	})
}
