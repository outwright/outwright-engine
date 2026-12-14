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
	"github.com/outwright/outwright-engine/model"
)

const defaultTimeout = 60 * time.Second

// NewHTTPClient is an HTTP client for DAV and feeds: TLS with the system's trust (o.RootCAs only
// in tests), no proxy, no cookies, and no redirect followed by itself (Client.Send follows them by
// hand). o.Timeout (60 s when zero) bounds connecting, the handshake and the wait for an answer's
// headers; a whole exchange gets five times that.
func NewHTTPClient(o lineconn.Options) *http.Client {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return httpx.New(httpx.Config{Protocol: "dav", Dial: timeout, Header: timeout, Total: 5 * timeout, RootCAs: o.RootCAs})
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

	// headersOnly reads no answer body.
	headersOnly bool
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

// authorization is the value of the Authorization header; empty without a credential.
func (c *Client) authorization() string {
	switch {
	case !c.Token.IsZero():
		return "Bearer " + c.Token.Reveal()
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
func (c *Client) Send(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte) (Reply, error) {
	target, last := u, 0
	for range MaxRedirects + 1 {
		if !schemeAllowed(target) {
			return Reply{}, fail(KindPlainRefused)
		}
		reply, err := c.once(ctx, method, target, header, body)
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

func (c *Client) once(ctx context.Context, method string, u *url.URL, header map[string]string, body []byte) (Reply, error) {
	var content io.Reader = http.NoBody
	if body != nil {
		content = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), content)
	if err != nil {
		return Reply{}, fail(KindMalformed)
	}
	for name, value := range header {
		req.Header.Set(name, lineconn.Clean(value))
	}
	if auth := c.authorization(); auth != "" && c.trusts(u) {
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
	reply.Body, err = httpx.ReadCapped(resp, MaxResponseBytes)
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
