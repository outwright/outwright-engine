// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// UnknownHost is a server name that does not exist (RFC 2606 reserves .invalid). Tests reach it
// only through Dial, which answers it without asking a resolver.
const UnknownHost = "mail.example.invalid"

// Dial connects as a net.Dialer does to an address whose host is an IP address or localhost
// (127.0.0.1: a fake on loopback), and answers any other host with no such host (a *net.DNSError that IsNotFound), as a
// resolver does for a name that does not exist: no test looks a name up. It fits
// lineconn.Options.Dial and httpx.Config.DialContext.
func Dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "localhost" {
		host, address = "127.0.0.1", net.JoinHostPort("127.0.0.1", port)
	}
	if net.ParseIP(host) == nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// UntrustedHTTPS is an HTTPS server on loopback whose certificate comes from a CA of its own that
// no client trusts; its address is host:port. Nothing reaches its handler but a client that
// skipped verifying it, which counts in the answer.
func UntrustedHTTPS(t testing.TB) (address string, reached func() int) {
	t.Helper()
	ca := NewCA(t)
	var n atomic.Int64
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	s.TLS = ca.ServerConfig(t, "127.0.0.1")
	s.StartTLS()
	t.Cleanup(s.Close)
	return s.Listener.Addr().String(), func() int { return int(n.Load()) }
}

// RefusedPort is a loopback address (host:port) nothing listens on: a connection to it is refused.
func RefusedPort(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}
