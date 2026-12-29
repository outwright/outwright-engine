// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package httpx is what every HTTP adapter shares: a bounded client that goes to the server
// directly, a client that follows no redirect itself, whether a host is this computer, and an
// answer's body read within a cap.
package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/wiretime"
)

// Config is how long a client waits, and whom it trusts.
type Config struct {
	// Dial bounds connecting and the TLS handshake.
	Dial time.Duration
	// Header bounds the wait for an answer's headers; 0 waits as long as the request's context.
	Header time.Duration
	// Total bounds a whole exchange; 0 leaves it to the request's context (an event source stays
	// open).
	Total time.Duration
	// RootCAs is the trust; nil is the system's (set only in tests).
	RootCAs *x509.CertPool
	// Control, when set, is asked before each connection with the address it goes to, resolved
	// ("ip:port"); an error refuses it (net.Dialer's Control).
	Control func(network, address string, c syscall.RawConn) error
	// DialContext connects in place of a net.Dialer (Dial and Control then unused); nil is the
	// dialer's, which looks the name up with the system's resolver. Only tests set it, to answer a
	// name without asking one.
	DialContext func(ctx context.Context, network, address string) (net.Conn, error)
	// Protocol names the protocol the client speaks (jmap, graph, dav, oauth) in the log of a
	// server's ask to wait.
	Protocol string
	// Waits is the servers' pauses a 429 or 503 is waited out with; nil is retry.Shared (tests set
	// their own).
	Waits *retry.Waits
	// RunOut, once closed, ends every request in flight and after it as a timeout, as Total
	// passing would; nil runs nothing out. Only tests set it, to run a wait out by hand.
	RunOut <-chan struct{}
}

// maxHeaderBytes caps an answer's header fields.
const maxHeaderBytes = 64 << 10

// New is a client with TLS 1.2 or later, no proxy (one named in the environment never sees a
// credential or the mail), no cookies, the answer's headers capped, and no redirect followed by
// itself: each caller decides where a 3xx may go. A server's ask to wait (429 or 503) is waited
// out and the request sent again (Retrying).
func New(c Config) *http.Client {
	dial := c.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: c.Dial, KeepAlive: 30 * time.Second, Control: c.Control}).DialContext
	}
	waits := c.Waits
	if waits == nil {
		waits = retry.Shared
	}
	var transport http.RoundTripper = &retrying{waits: waits, protocol: c.Protocol, next: timed{&http.Transport{
		Proxy:                  nil,
		DialContext:            dial,
		TLSClientConfig:        &tls.Config{RootCAs: c.RootCAs, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    c.Dial,
		ResponseHeaderTimeout:  c.Header,
		MaxResponseHeaderBytes: maxHeaderBytes,
		ForceAttemptHTTP2:      true,
		IdleConnTimeout:        90 * time.Second,
	}}}
	if c.RunOut != nil {
		transport = &runsOut{done: c.RunOut, next: transport}
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       c.Total,
		CheckRedirect: refuseRedirect,
	}
}

// timed tells wiretime of each request: its method and server, and the time to its answer's
// headers (the body is not waited for); failed when it got no answer or a 4xx or 5xx.
type timed struct{ next http.RoundTripper }

func (t timed) RoundTrip(r *http.Request) (*http.Response, error) {
	if !wiretime.On() {
		return t.next.RoundTrip(r)
	}
	started := time.Now()
	resp, err := t.next.RoundTrip(r)
	status := 0
	if err == nil {
		status = resp.StatusCode
	}
	wiretime.Observe(wiretime.Request{Protocol: "http", Op: wiretime.Verb(r.Method), Server: serverOf(r.URL),
		Started: started, Took: time.Since(started), Failed: err != nil || status >= 400, Status: status})
	return resp, err
}

// Base is the transport under h's retries and timing (or h's own, or the default when h has none), for a
// test that checks how it connects.
func Base(h *http.Client) http.RoundTripper {
	rt := h.Transport
	for range 4 {
		switch t := rt.(type) {
		case nil:
			return http.DefaultTransport
		case *retrying:
			rt = t.next
		case timed:
			rt = t.next
		case *runsOut:
			rt = t.next
		default:
			return t
		}
	}
	return rt
}

// serverOf is u's host and port, the scheme's port when u names none.
func serverOf(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	if u.Scheme == "http" {
		return wiretime.Server(u.Hostname(), 80)
	}
	return wiretime.Server(u.Hostname(), 443)
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NoRedirects is h (nil: a default client) following no redirect itself: a credential goes to no
// host it was not meant for, whichever client was given, and a 3xx comes back as the answer.
func NoRedirects(h *http.Client) *http.Client {
	var c http.Client
	if h != nil {
		c = *h
	}
	c.CheckRedirect = refuseRedirect
	return &c
}

// IsLoopback is whether host is this computer: localhost (with or without a final dot, which
// resolvers answer with this computer, RFC 6761 §6.3), ::1 or any of 127.0.0.0/8, in any case,
// with or without the brackets of an IPv6 literal. An address with a final dot is not: it is no
// literal but a name the dialer asks DNS for, so a plain connection allowed to it could go
// wherever DNS answers.
func IsLoopback(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if host == "localhost" || host == "localhost." {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ErrTooLarge is an answer whose body is past the cap.
var ErrTooLarge = errors.New("httpx: answer too large")

// ReadCapped is resp's body, at most limit bytes: ErrTooLarge past it (told by Content-Length
// before anything is read), the reader's error when reading fails.
func ReadCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, ErrTooLarge
	}
	read := limit
	if read < math.MaxInt64 {
		read++
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, read))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, ErrTooLarge
	}
	return body, nil
}

// MaxRetryAfterText is the longest Retry-After value read: a number of seconds or an HTTP date
// is far shorter.
const MaxRetryAfterText = 64

// longestRetryAfter bounds the wait a Retry-After may ask for, so no value overflows a duration.
const longestRetryAfter = 365 * 24 * time.Hour

// RetryAfter is the wait a Retry-After value asks for (RFC 9110 section 10.2.3) at now: its
// seconds, or the time until its HTTP date, never below zero nor above a year. given is false for
// no value; one longer than MaxRetryAfterText, or neither seconds nor a date, is given with no wait.
func RetryAfter(value string, now time.Time) (wait time.Duration, given bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if len(value) > MaxRetryAfterText {
		return 0, true
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		secs = min(max(secs, 0), int64(longestRetryAfter/time.Second))
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		return min(max(at.Sub(now), 0), longestRetryAfter), true
	}
	return 0, true
}

// runsOut ends every request as a timeout once done is closed: the one in flight, whose context is
// cancelled with context.DeadlineExceeded as its cause, and each one after.
type runsOut struct {
	done <-chan struct{}
	next http.RoundTripper
}

func (r *runsOut) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case <-r.done:
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, context.DeadlineExceeded
	default:
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	finished := make(chan struct{})
	go func() {
		select {
		case <-r.done:
			cancel(context.DeadlineExceeded)
		case <-finished:
		}
	}()
	resp, err := r.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		close(finished)
		cancel(nil)
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	resp.Body = &endsWith{ReadCloser: resp.Body, ctx: ctx, finish: func() { close(finished); cancel(nil) }}
	return resp, nil
}

// endsWith is an answer's body that, read after the wait ran out, fails as a timeout, and that
// releases the request's context when closed.
type endsWith struct {
	io.ReadCloser
	ctx    context.Context
	finish func()
	once   sync.Once
}

func (b *endsWith) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && errors.Is(context.Cause(b.ctx), context.DeadlineExceeded) {
		return n, context.DeadlineExceeded
	}
	return n, err
}

func (b *endsWith) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.finish)
	return err
}
