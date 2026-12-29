// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
)

const defaultTimeout = 60 * time.Second

// NewHTTPClient is an HTTP client for Graph: TLS with the system's trust (o.RootCAs only in
// tests), no proxy, no cookies, and no redirect followed (a token would go with it, so the 3xx
// itself comes back). o.Timeout (60 s when zero) bounds connecting, the handshake and the wait for
// an answer's headers; a whole exchange gets five times that.
func NewHTTPClient(o lineconn.Options) *http.Client {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return httpx.New(httpx.Config{Protocol: "graph", Dial: timeout, Header: timeout, Total: 5 * timeout, RootCAs: o.RootCAs,
		DialContext: o.Dial})
}

// fetched is one answer: its status and its body.
type fetched struct {
	status int
	body   []byte
}

// cappedFetch sends one request and is its answer with at most limit bytes of body; past the
// limit it is KindTooLarge, a transport failure KindNet (with the context's error when it ended),
// and a call that ended while it waited out Graph's pause, never sent, KindThrottled.
func cappedFetch(ctx context.Context, c *http.Client, req *http.Request, limit int) (fetched, error) {
	resp, err := c.Do(req)
	if errors.Is(err, httpx.ErrNotSent) {
		return fetched{}, &Error{Kind: KindThrottled, Err: ctx.Err()}
	}
	if err != nil {
		if fault := setupErr(err); fault != nil {
			return fetched{}, fault
		}
		return fetched{}, netErr(ctx)
	}
	defer resp.Body.Close()
	body, err := httpx.ReadCapped(resp, int64(limit))
	switch {
	case errors.Is(err, httpx.ErrTooLarge):
		return fetched{}, fail(KindTooLarge)
	case err != nil:
		return fetched{}, netErr(ctx)
	}
	return fetched{status: resp.StatusCode, body: body}, nil
}

// setupErr is KindCertificate or KindUnknownHost when a request failed on a server that cannot be
// reached safely or does not exist; nil for anything else. The transport's error, which names the
// URL, is not kept.
func setupErr(err error) error {
	switch lineconn.SetupFault(err) {
	case lineconn.ErrCertificate:
		return fail(KindCertificate)
	case lineconn.ErrUnknownHost:
		return fail(KindUnknownHost)
	}
	return nil
}

// netErr is KindNet, carrying the context's error when it ended (never the transport's, which
// names the URL).
func netErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return &Error{Kind: KindNet, Err: err}
	}
	return fail(KindNet)
}
