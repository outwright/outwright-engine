// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// A server named with its scheme is asked over it: an HTTPS server on loopback (a server on the
// same machine) over HTTPS, its session's URLs on that same address.
func TestAnHTTPSServerOnLoopbackIsAskedOverHTTPS(t *testing.T) {
	var base string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/jmap" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"capabilities":{"urn:ietf:params:jmap:core":{},"urn:ietf:params:jmap:mail":{}},` +
			`"accounts":{"a1":{"name":"a","isPersonal":true,"accountCapabilities":{"urn:ietf:params:jmap:mail":{}}}},` +
			`"primaryAccounts":{"urn:ietf:params:jmap:mail":"a1"},"username":"a","state":"1",` +
			`"apiUrl":"` + base + `/jmap/","downloadUrl":"` + base + `/d/{accountId}/{blobId}/{name}?type={type}",` +
			`"uploadUrl":"` + base + `/u/{accountId}/","eventSourceUrl":"` + base + `/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
	}))
	t.Cleanup(s.Close)
	base = s.URL
	host := strings.TrimPrefix(s.URL, "https://")
	c, _, err := Open(context.Background(), s.Client(), "https://"+host, Auth{User: "a", Password: model.NewSecret("x")})
	if err != nil {
		t.Fatalf("an HTTPS server on loopback: %v", err)
	}
	if c.Session().APIURL != base+"/jmap/" {
		t.Errorf("api %q", c.Session().APIURL)
	}
	// Plain HTTP stays for loopback alone.
	if _, err := endpointOf("http://mail.example.org"); err == nil {
		t.Error("plain HTTP to a server elsewhere was taken")
	}
}

// A server named without its scheme is asked over HTTPS, a server on loopback too: plain HTTP
// carries a password in the clear, so it is taken only when the scheme is named.
func TestALoopbackServerNamedWithoutItsSchemeIsAskedOverHTTPS(t *testing.T) {
	for _, host := range []string{"127.0.0.1:8080", "localhost", "[::1]:99"} {
		e, err := endpointOf(host)
		if err != nil || e.scheme != "https" {
			t.Errorf("%s: %+v %v, want https", host, e, err)
		}
	}
	if e, err := endpointOf("http://127.0.0.1:8080"); err != nil || e.scheme != "http" {
		t.Errorf("plain HTTP named to loopback: %+v %v", e, err)
	}
}

// An event source whose server takes the request and never answers it is given up on within its
// bound, not waited on until the watch is cancelled.
func TestAnEventSourceThatNeverAnswersIsGivenUp(t *testing.T) {
	var base string
	reached := make(chan struct{}, 1)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jmap" {
			_, _ = w.Write([]byte(`{"capabilities":{"urn:ietf:params:jmap:core":{},"urn:ietf:params:jmap:mail":{}},` +
				`"primaryAccounts":{"urn:ietf:params:jmap:mail":"a1"},"username":"a","state":"1","apiUrl":"` + base +
				`/jmap/","eventSourceUrl":"` + base + `/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
			return
		}
		reached <- struct{}{}
		select { // the stream's headers never come
		case <-hold:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(s.Close)
	base = s.URL
	c, _, err := Open(context.Background(), nil, s.URL, Auth{User: "a", Password: model.NewSecret("x")})
	if err != nil {
		t.Fatal(err)
	}
	// The bound runs out by hand, once the server holds the stream's request.
	bound := make(chan func(), 1)
	was := eventHeadersTimer
	eventHeadersTimer = func(_ time.Duration, f func()) func() bool {
		bound <- f
		return func() bool { return true }
	}
	t.Cleanup(func() { eventHeadersTimer = was })
	ended := make(chan error, 1)
	go func() {
		ended <- c.Watch(wait.Context(t), []string{"Email"}, time.Minute, nil, func(map[string]string) {})
	}()
	runOut := wait.Recv(t, "the watch starts its bound", bound)
	wait.Recv(t, "the server holds the stream's request", reached)
	runOut()
	if err := wait.Recv(t, "the watch ends", ended); errors.Is(err, ErrCancelled) || err == nil {
		t.Fatalf("the watch ended with %v for headers that never came", err)
	}
}
