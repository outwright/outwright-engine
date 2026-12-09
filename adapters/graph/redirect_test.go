// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"net/http"
	"net/http/httptest"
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

// Graph answering with a redirect is not followed with the token, whichever client Graph is asked
// with.
func TestAGraphRequestFollowsNoRedirect(t *testing.T) {
	srv, reached := redirecting(t)
	c, err := NewClient(srv.URL+"/v1.0/", func(context.Context) (model.Secret, error) { return model.NewSecret("token"), nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP = &http.Client{}
	if _, err := c.Calendars(context.Background()); err == nil {
		t.Fatal("a redirect answered as calendars")
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect's target was asked %d times", n)
	}
}
