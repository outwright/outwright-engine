// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// redirecting is a server that redirects every request to another one, and how often that other
// one was reached.
func redirecting(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(200)
	}))
	t.Cleanup(elsewhere.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	return srv, &reached
}

// A DAV server's redirect is followed only by the client's own rules, whichever client it is asked
// with: one to another port gets neither the credential nor a request.
func TestADAVRequestFollowsOnlyItsOwnRedirectRules(t *testing.T) {
	srv, reached := redirecting(t)
	u, _ := url.Parse(srv.URL + "/dav/")
	c := Client{HTTP: &http.Client{}, User: "anna", Password: model.NewSecret("the-password"), Hosts: []string{"127.0.0.1"}}
	if _, err := c.Send(context.Background(), "PROPFIND", u, nil, nil); err == nil {
		t.Fatal("a redirect to another port was followed")
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect's target was asked %d times", n)
	}
}
