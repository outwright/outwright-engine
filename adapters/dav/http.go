// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
)

const defaultTimeout = 60 * time.Second

// NewHTTPClient is an HTTP client for DAV and feeds: TLS with the system's trust (o.RootCAs only
// in tests), no proxy, no cookies, and no redirect followed by itself (Client.Send follows them by
// hand). o.Timeout (60 s when zero) bounds connecting, the handshake and the wait for an answer's
// headers; a whole exchange gets five times that. o.RunOut, closed, ends every request as a timeout
// (tests set it, to run a slow server's wait out by hand).
func NewHTTPClient(o lineconn.Options) *http.Client {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return httpx.New(httpx.Config{Protocol: "dav", Dial: timeout, Header: timeout, Total: 5 * timeout, RootCAs: o.RootCAs,
		DialContext: o.Dial, RunOut: o.RunOut})
}

var defaultHTTP = sync.OnceValue(func() *http.Client { return NewHTTPClient(lineconn.Options{}) })

// Client sends DAV requests: HTTPS anywhere, plain HTTP only to this computer, redirects followed
// by hand, and the credential only to Hosts. A Basic password, or a bearer Token when it is set.
type Client struct {
	// HTTP is the client to send with; nil is NewHTTPClient with no options.
	HTTP *http.Client
	User string
	// Password and Token are the credential; Token (a bearer token) goes instead of the password
	// when it is set.
	Password, Token model.Secret
	// Hosts are the host names the credential goes to and a credentialed request may be
	// redirected to. With a credential and no Hosts, it goes nowhere; without a credential, a
	// redirect may go anywhere.
	Hosts []string
	// TokenRefusedAs400 takes a 400 naming DAV:valid-sync-token as the token refused, as Google's
	// CardDAV answers one it no longer knows (RFC 6578 › 3.2 says 403 or 409).
	TokenRefusedAs400 bool
	// Renew, when set, is asked for a fresh token once a request's Token is refused (401): the
	// request goes once more with it (never a third time), and the later ones with it too. False
	// when there is none worth a try.
	Renew func(ctx context.Context, refused model.Secret) (model.Secret, bool)

	// Limits are the bounds the client holds answers to; a zero field is its default.
	Limits Limits

	// Account is the account (its id) the client is for, named with its server's asks to wait;
	// "" for none.
	Account string

	// headersOnly reads no answer body.
	headersOnly bool
	// renewed is the token Renew gave, shared by the copies of the client; nil keeps none past
	// the request (NewCalDAV and NewCardDAV give one).
	renewed *renewedToken
}

// renewedToken is a token Renew gave in place of Token.
type renewedToken struct {
	mu    sync.Mutex
	token model.Secret
}

// token is the bearer token the requests go with: the renewed one, else Token.
func (c *Client) token() model.Secret {
	if c.renewed != nil {
		c.renewed.mu.Lock()
		defer c.renewed.mu.Unlock()
		if !c.renewed.token.IsZero() {
			return c.renewed.token
		}
	}
	return c.Token
}

// Reply is one HTTP answer: its status, the URL that gave it (after redirects), its headers and
// its body.
type Reply struct {
	Status int
	URL    *url.URL
	Header http.Header
	Body   []byte
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return httpx.NoRedirects(c.HTTP)
	}
	return defaultHTTP()
}

// authorization is the value of the Authorization header; empty without a credential. A token
// loses CR, LF and NUL, as every header value does; a password goes base64-encoded.
func (c *Client) authorization() string {
	return c.authorizationWith(c.token())
}

// authorizationWith is authorization with token as the bearer token.
func (c *Client) authorizationWith(token model.Secret) string {
	switch {
	case !token.IsZero():
		return "Bearer " + lineconn.Clean(token.Reveal())
	case c.User != "" || !c.Password.IsZero():
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(c.User+":"+c.Password.Reveal()))
	}
	return ""
}

// trusts is whether u's host may get the credential, and so a credentialed redirect.
func (c *Client) trusts(u *url.URL) bool {
	if len(c.Hosts) == 0 {
		return c.authorization() == ""
	}
	host := normalize(u.Hostname())
	return host != "" && slices.ContainsFunc(c.Hosts, func(h string) bool { return normalize(h) == host })
}

// Send sends one request and follows up to MaxRedirects redirects: to a trusted host on the same
// scheme and port only when the request carries a credential, never from HTTPS to HTTP, and a 303 as a GET. header values
// lose CR, LF and NUL. A status is an answer, not an error; the answer's body is read up to
// MaxResponseBytes.
//
// A token refused (401) is renewed once by Renew, when set, and the request sent again with it.
func (c *Client) Send(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte) (Reply, error) {
	used := c.token()
	reply, err := c.send(ctx, method, u, header, body, used)
	if err != nil || reply.Status != http.StatusUnauthorized || used.IsZero() || c.Renew == nil {
		return reply, err
	}
	fresh, ok := c.Renew(ctx, used)
	if !ok || fresh.IsZero() {
		return reply, nil
	}
	if c.renewed != nil {
		c.renewed.mu.Lock()
		c.renewed.token = fresh
		c.renewed.mu.Unlock()
	}
	return c.send(ctx, method, u, header, body, fresh)
}

// send is Send with token as the bearer token, never renewed.
func (c *Client) send(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte, token model.Secret) (Reply, error) {
	target, last := u, 0
	for range MaxRedirects + 1 {
		if !schemeAllowed(target) {
			return Reply{}, fail(KindPlainRefused)
		}
		reply, err := c.once(ctx, method, target, header, body, token)
		if err != nil {
			return Reply{}, err
		}
		switch reply.Status {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			return reply, nil
		}
		last = reply.Status
		location := reply.Header.Get("Location")
		next, err := target.Parse(location)
		if location == "" || err != nil {
			return Reply{}, fail(KindMalformed)
		}
		if strings.EqualFold(target.Scheme, "https") && !strings.EqualFold(next.Scheme, "https") {
			return Reply{}, fail(KindPlainRefused)
		}
		if !c.trusts(next) || (c.authorization() != "" && !sameSchemeAndPort(target, next)) {
			return Reply{}, &Error{Kind: KindOffDomainRedirect, Host: next.Hostname()}
		}
		if reply.Status == http.StatusSeeOther {
			method, body = http.MethodGet, nil
		}
		target = next
	}
	return Reply{}, statusError(last)
}

func (c *Client) once(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte, token model.Secret) (Reply, error) {
	var content io.Reader = http.NoBody
	if body != nil {
		content = bytes.NewReader(body)
	}
	if c.Account != "" && retry.AccountOf(ctx) == "" {
		ctx = retry.WithAccount(ctx, c.Account)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), content)
	if err != nil {
		return Reply{}, fail(KindMalformed)
	}
	for name, value := range header {
		req.Header.Set(name, lineconn.Clean(value))
	}
	if auth := c.authorizationWith(token); auth != "" && c.trusts(u) {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.http().Do(req)
	if errors.Is(err, httpx.ErrNotSent) && ctx.Err() == nil {
		// Ended waiting out the server's pause, never sent, the caller still waiting: the server
		// asking to wait. A caller that ended keeps its context's error.
		return Reply{}, statusError(http.StatusTooManyRequests)
	}
	if err != nil {
		return Reply{}, netError(err)
	}
	defer resp.Body.Close()
	at := *u
	reply := Reply{Status: resp.StatusCode, URL: &at, Header: resp.Header}
	if c.headersOnly {
		return reply, nil
	}
	reply.Body, err = httpx.ReadCapped(resp, int64(c.limits().MaxResponseBytes))
	switch {
	case errors.Is(err, httpx.ErrTooLarge):
		return Reply{}, fail(KindTooLarge)
	case err != nil:
		return Reply{}, netError(err)
	}
	return reply, nil
}

// normalize is a host name in lower case without its final dots.
// sameSchemeAndPort is whether a and b share their scheme and port (the scheme's own when none is
// written), so a credential follows a redirect only within its origin's scheme and port.
func sameSchemeAndPort(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return "443"
}

func normalize(host string) string {
	return strings.TrimRight(strings.ToLower(host), ".")
}

// schemeAllowed is HTTPS anywhere, plain HTTP only to this computer.
func schemeAllowed(u *url.URL) bool {
	host := u.Hostname()
	if host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return true
	case "http":
		return httpx.IsLoopback(host)
	}
	return false
}
