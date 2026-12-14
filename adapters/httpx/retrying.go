// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
)

// ErrNotSent is a request that ended while it waited out its server's pause, before it was sent:
// the server never saw it.
var ErrNotSent = errors.New("httpx: not sent: the server asked to wait")

// maxDrained is the most of a 429's or 503's body kept while the request waits to go again.
const maxDrained = 64 << 10

// retrying waits out a server's ask to wait: before each request the pause of its server and
// credential (PauseKey, shared by every client on waits), and on a 429, or a 503 to a request safe
// to repeat, its Retry-After (else the backoff), then sends the request again, at most retry.Tries
// times: the last 429 or 503 is the answer then. A 503 may come after the server (or the one
// behind a gateway) took the request, so a POST or PATCH answered so (a token exchange, a send) is
// not sent again. A request whose body cannot be read again (no GetBody) is not sent again
// either. A request whose context ends during a wait, or cannot outlast it (its deadline sooner),
// has the server's last answer as its own, or, never sent, ErrNotSent with the context's error.
type retrying struct {
	waits    *retry.Waits
	protocol string
	next     http.RoundTripper
}

func (r *retrying) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	server := PauseKey(req.URL, req.Header.Get("Authorization"))
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	var last *http.Response
	for tries := 0; ; tries++ {
		if err := r.await(ctx, server); err != nil {
			if last != nil {
				return last, nil
			}
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		attempt := req
		if last != nil {
			attempt = req.Clone(ctx)
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return last, nil
				}
				attempt.Body = body
			}
		}
		resp, err := r.next.RoundTrip(attempt)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			r.waits.Answered(server)
			return resp, nil
		}
		asked, _ := RetryAfter(resp.Header.Get("Retry-After"), time.Now())
		r.waits.Busy(r.protocol, server, req.Method, strconv.Itoa(resp.StatusCode), asked)
		repeat := resp.StatusCode == http.StatusTooManyRequests || safeToRepeat(req.Method)
		if !replayable || !repeat || tries >= retry.Tries {
			return resp, nil
		}
		last = kept(resp)
	}
}

// await waits out server's pause, when it has one: ErrNotSent with the context's error when ctx
// ends first, or at once when its deadline comes before the pause is over.
func (r *retrying) await(ctx context.Context, server string) error {
	left := r.waits.Left(server)
	if left <= 0 {
		// No pause: a ctx that ended is the request's own end, which sending it says.
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < left {
		return fmt.Errorf("%w: %w", ErrNotSent, context.DeadlineExceeded)
	}
	if err := r.waits.Wait(ctx, server); err != nil {
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	return nil
}

// PauseKey is what a request to u with the Authorization header authorization waits under: its
// server, and its credential when it carries one, so the accounts on one host (a provider's shared
// API host, throttled per account) are paused apart. The credential is only hashed, and the key is
// never written anywhere.
func PauseKey(u *url.URL, authorization string) string {
	server := Server(u)
	if auth := authorization; auth != "" {
		sum := sha256.Sum256([]byte(auth))
		return server + "#" + hex.EncodeToString(sum[:8])
	}
	return server
}

// safeToRepeat is whether a request of method may be sent twice with no harm (RFC 9110 section
// 9.2.2, and WebDAV's reads).
func safeToRepeat(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, "PROPFIND", "REPORT":
		return true
	}
	return false
}

// kept is resp with at most maxDrained of its body read and its connection given back, the body
// kept to be the answer should no other come.
func kept(resp *http.Response) *http.Response {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDrained))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp
}

// Unwrap is the transport the requests go out on.
func (r *retrying) Unwrap() http.RoundTripper { return r.next }

// Server is the name a URL's server is paused under: its host and port (the scheme's own when it
// names none), lowercased.
func Server(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
		if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
