// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// A JMAP server is asked directly: a proxy named in the environment (HTTPS_PROXY) never sees the
// account's credential or mail.
func TestJMAPIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	_, host := startServer(t)
	c, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password))
	if err != nil {
		t.Fatal(err)
	}
	rt := c.http.Transport
	if wrapped, ok := rt.(interface{ Unwrap() http.RoundTripper }); ok {
		rt = wrapped.Unwrap()
	}
	transport, ok := rt.(*http.Transport)
	if rt == nil {
		transport, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		t.Fatalf("transport %T", c.http.Transport)
	}
	if transport.Proxy != nil {
		remote := &http.Request{URL: &url.URL{Scheme: "https", Host: "jmap.example.org"}}
		if via, err := transport.Proxy(remote); err != nil || via != nil {
			t.Fatalf("asked through %v (%v)", via, err)
		}
	}
}
