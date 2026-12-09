// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The HTTP layer of Sources/OutwrightDAV/HTTPClient.swift: redirects by hand, credentials only
// to the hosts given, answers bounded in size and time.

// seen is what a test server was asked.
type seen struct {
	mu    sync.Mutex
	paths []string
	auth  []string
}

func (s *seen) add(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	s.auth = append(s.auth, r.Header.Get("Authorization"))
}

func (s *seen) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths)
}

// tlsServer is a server with the test CA's certificate for 127.0.0.1 and localhost.
func tlsServer(t *testing.T, ca *fakes.CA, handler http.HandlerFunc) (*httptest.Server, *seen) {
	t.Helper()
	s := &seen{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.add(r)
		handler(w, r)
	}))
	server.TLS = ca.ServerConfig(t)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, s
}

func plainServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *seen) {
	t.Helper()
	s := &seen{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.add(r)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server, s
}

func mustURL(t *testing.T, text string) *url.URL {
	t.Helper()
	u, err := url.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func port(t *testing.T, server *httptest.Server) string {
	t.Helper()
	return mustURL(t, server.URL).Port()
}

func withPassword(ca *fakes.CA, hosts ...string) *Client {
	return &Client{HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()}), User: "jk@example.org",
		Password: model.NewSecret("secret"), Hosts: hosts}
}

func redirectTo(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
	}
}

func fine(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "fine") }

const basic = "Basic amtAZXhhbXBsZS5vcmc6c2VjcmV0" // jk@example.org:secret

func TestARedirectToAnotherHostIsNotFollowedWithTheCredential(t *testing.T) {
	ca := fakes.NewCA(t)
	other, otherSeen := tlsServer(t, ca, fine)
	first, firstSeen := tlsServer(t, ca, redirectTo("https://localhost:"+port(t, other)+"/dav/"))
	_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "PROPFIND", mustURL(t, first.URL+"/"), nil, nil)
	if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "localhost"}) {
		t.Errorf("got %v", err)
	}
	if otherSeen.count() != 0 {
		t.Error("the other host was asked")
	}
	if firstSeen.auth[0] != basic {
		t.Errorf("the trusted host got %q", firstSeen.auth[0])
	}
}

func TestARedirectWithinTheHostKeepsTheCredentialAndMethod(t *testing.T) {
	ca := fakes.NewCA(t)
	server, s := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			redirectTo("/b")(w, r)
		case "/b":
			w.Header().Set("Location", "https://localhost:"+r.Host[strings.LastIndexByte(r.Host, ':')+1:]+"/c")
			w.WriteHeader(http.StatusPermanentRedirect)
		default:
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(207)
			_, _ = w.Write(body)
		}
	})
	reply, err := withPassword(ca, "127.0.0.1", "localhost").Send(context.Background(), "PROPFIND", mustURL(t, server.URL+"/a"), nil, []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Status != 207 || string(reply.Body) != "body" || reply.URL.Path != "/c" {
		t.Errorf("reply %d %q at %v", reply.Status, reply.Body, reply.URL)
	}
	want := []string{"PROPFIND /a", "PROPFIND /b", "PROPFIND /c"}
	if fmt.Sprint(s.paths) != fmt.Sprint(want) || fmt.Sprint(s.auth) != fmt.Sprint([]string{basic, basic, basic}) {
		t.Errorf("asked %v with %v", s.paths, s.auth)
	}
}

func TestA303TurnsIntoAGet(t *testing.T) {
	ca := fakes.NewCA(t)
	server, s := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post" {
			w.Header().Set("Location", "/result")
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%d", len(body))
	})
	reply, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "POST", mustURL(t, server.URL+"/post"), nil, []byte("data"))
	if err != nil || string(reply.Body) != "0" || s.paths[1] != "GET /result" {
		t.Errorf("%v %q %v", err, reply.Body, s.paths)
	}
}

func TestWithoutACredentialARedirectGoesAnywhere(t *testing.T) {
	ca := fakes.NewCA(t)
	other, otherSeen := tlsServer(t, ca, fine)
	first, _ := tlsServer(t, ca, redirectTo("https://localhost:"+port(t, other)+"/feed.ics"))
	c := &Client{HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()})}
	reply, err := c.Send(context.Background(), "GET", mustURL(t, first.URL+"/"), nil, nil)
	if err != nil || string(reply.Body) != "fine" || reply.URL.Host != "localhost:"+port(t, other) {
		t.Fatalf("%v %q", err, reply.Body)
	}
	if otherSeen.auth[0] != "" {
		t.Error("a credential went")
	}
}

func TestHTTPSToHTTPIsRefused(t *testing.T) {
	ca := fakes.NewCA(t)
	plain, plainSeen := plainServer(t, fine)
	first, _ := tlsServer(t, ca, redirectTo(plain.URL+"/"))
	for _, c := range []*Client{withPassword(ca, "127.0.0.1"), {HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()})}} {
		if _, err := c.Send(context.Background(), "GET", mustURL(t, first.URL+"/"), nil, nil); !errors.Is(err, ErrPlainRefused) {
			t.Errorf("got %v", err)
		}
	}
	if plainSeen.count() != 0 {
		t.Error("the plain server was asked")
	}
}

func TestPlainHTTPGoesOnlyToLoopback(t *testing.T) {
	c := &Client{User: "jk@example.org", Password: model.NewSecret("secret"), Hosts: []string{"dav.example.org"}}
	for _, text := range []string{"http://dav.example.org/", "http://127.example.org/", "http://127.0.0.1.example.org/",
		"http://localhost.example.org/", "ftp://127.0.0.1/", "https:///x"} {
		if _, err := c.Send(context.Background(), "GET", mustURL(t, text), nil, nil); !errors.Is(err, ErrPlainRefused) {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestTooManyRedirectsEndWithTheirStatus(t *testing.T) {
	ca := fakes.NewCA(t)
	server, s := tlsServer(t, ca, redirectTo("/again"))
	_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "GET", mustURL(t, server.URL+"/"), nil, nil)
	if !errors.Is(err, &Error{Kind: KindStatus, Status: http.StatusFound}) || s.count() != MaxRedirects+1 {
		t.Errorf("%v after %d", err, s.count())
	}
}

func TestAHugeAnswerIsCutOffAtTheLimit(t *testing.T) {
	ca := fakes.NewCA(t)
	chunk := make([]byte, 1<<20)
	// How many megabytes the streaming server got out before the client stopped taking them.
	wrote := make(chan int, 1)
	streamed, _ := tlsServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
		n := 0
		defer func() { wrote <- n }()
		for range 100 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			n++
		}
	})
	declared, _ := tlsServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(100<<20))
		_, _ = w.Write(chunk)
	})
	for _, server := range []*httptest.Server{streamed, declared} {
		_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "GET", mustURL(t, server.URL+"/"), nil, nil)
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("got %v", err)
		}
	}
	// The read stops at the limit: what the server got out is the limit and what the buffers on the
	// way hold, far from the whole hundred megabytes.
	if n := wait.Recv(t, "the streaming server stops", wrote); n > 2*MaxResponseBytes>>20 {
		t.Errorf("%d MB read of a %d MB limit", n, MaxResponseBytes>>20)
	}
}

// A server that never answers is given up on at the client's timeout, here one already over.
func TestASlowServerTimesOut(t *testing.T) {
	ca := fakes.NewCA(t)
	ended := make(chan struct{})
	server, _ := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-ended:
		}
	})
	t.Cleanup(func() { close(ended) })
	c := withPassword(ca, "127.0.0.1")
	c.HTTP = NewHTTPClient(lineconn.Options{RootCAs: ca.Pool(), Timeout: time.Nanosecond})
	wait.Returns(t, "the call ends", func() {
		if _, err := c.Send(context.Background(), "GET", mustURL(t, server.URL+"/"), nil, nil); !errors.Is(err, ErrNet) {
			t.Errorf("got %v", err)
		}
	})
}

func TestACancelledCallEnds(t *testing.T) {
	ca := fakes.NewCA(t)
	server, _ := tlsServer(t, ca, fine)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := withPassword(ca, "127.0.0.1").Send(ctx, "GET", mustURL(t, server.URL+"/"), nil, nil)
	if !errors.Is(err, ErrNet) || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestHeaderValuesLoseLineBreaks(t *testing.T) {
	ca := fakes.NewCA(t)
	var got string
	server, _ := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("If-Match") })
	_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "GET", mustURL(t, server.URL+"/"),
		map[string]string{"If-Match": "\"a\"\r\nX-Evil: 1\x00"}, nil)
	if err != nil || got != `"a"X-Evil: 1` {
		t.Errorf("%v %q", err, got)
	}
}

func TestABearerTokenGoesInsteadOfAPassword(t *testing.T) {
	ca := fakes.NewCA(t)
	server, s := tlsServer(t, ca, fine)
	c := &Client{HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()}), User: "jk@example.org",
		Token: model.NewSecret("tok"), Hosts: []string{"127.0.0.1"}}
	if _, err := c.Send(context.Background(), "GET", mustURL(t, server.URL+"/"), nil, nil); err != nil || s.auth[0] != "Bearer tok" {
		t.Errorf("%v %q", err, s.auth)
	}
}

func TestAnAnswerAsksForCredentialsOnce(t *testing.T) {
	ca := fakes.NewCA(t)
	server, s := tlsServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	reply, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "GET", mustURL(t, server.URL+"/"), nil, nil)
	if err != nil || reply.Status != 401 || s.count() != 1 {
		t.Errorf("%v %d after %d", err, reply.Status, s.count())
	}
}

func TestCredentialsNeverPrint(t *testing.T) {
	c := Client{User: "jk@example.org", Password: model.NewSecret("hunter2-secret"), Token: model.NewSecret("hunter2-token")}
	for _, text := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%v", &c)} {
		if strings.Contains(text, "hunter2") {
			t.Errorf("printed %s", text)
		}
	}
}

// TestRetryableIsNotTheServersTrouble: as the app's queue, a failure on the server's side (a
// refusal, a status, an answer it could not read) is not worth trying again unchanged; the
// connection, the sign-in and the account's setup are, once put right.
func TestRetryableIsNotTheServersTrouble(t *testing.T) {
	for kind, want := range map[Kind]bool{KindNet: true, KindUnauthorized: true, KindOffDomainRedirect: true,
		KindPlainRefused: true, KindTooLarge: true, KindNotFound: false, KindPreconditionFailed: false,
		KindAttendeeChangeRefused: false, KindTokenInvalid: false, KindStatus: false, KindMalformed: false} {
		if got := (&Error{Kind: kind}).Retryable(); got != want {
			t.Errorf("%v: %v", kind, got)
		}
	}
}

func TestStatusesMapToTheirErrors(t *testing.T) {
	refusal := []byte(`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:allowed-attendee-scheduling-object-change/></D:error>`)
	for _, c := range []struct {
		status int
		body   []byte
		want   error
	}{
		{204, nil, nil}, {401, nil, ErrUnauthorized}, {404, nil, ErrNotFound}, {412, nil, ErrPreconditionFailed},
		{500, nil, &Error{Kind: KindStatus, Status: 500}}, {403, refusal, ErrAttendeeChangeRefused},
		{412, refusal, ErrAttendeeChangeRefused}, {403, nil, &Error{Kind: KindStatus, Status: 403}},
	} {
		if err := check(Reply{Status: c.status, Body: c.body}); c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%d: %v", c.status, err)
		}
	}
}

func TestOriginsAndSameResources(t *testing.T) {
	base := mustURL(t, "https://dav.example.org/books/b1/")
	for text, want := range map[string]bool{"https://DAV.example.org.:443/x": true, "/x": true,
		"http://dav.example.org/x": false, "https://dav.example.org:8443/x": false, "https://evil.example.net/x": false} {
		u, _ := resolve(text, base)
		if got := sameOrigin(u, base); got != want {
			t.Errorf("%s: %v", text, got)
		}
	}
	if !same(mustURL(t, "https://dav.example.org/books/b1"), base) || same(mustURL(t, "https://dav.example.org/books/b2/"), base) {
		t.Error("same")
	}
	if _, ok := resolve("", base); ok {
		t.Error("an empty href resolved")
	}
}

// TestAnErrorNeverCarriesTheAddress: a private feed's address is a secret of its own (its path
// or query is the key), so no error prints a request's path or query.
func TestAnErrorNeverCarriesTheAddress(t *testing.T) {
	const address = "https://127.0.0.1:1/calendar/ical/private-SECRETTOKEN/basic.ics?key=SECRET2"
	u := mustURL(t, address)
	_, feedErr := FeedClient{}.Fetch(bg, u, "", "")
	_, calErr := calDAV(u).Calendars(bg)
	for name, err := range map[string]error{"feed": feedErr, "caldav": calErr} {
		if !errors.Is(err, ErrNet) {
			t.Errorf("%s: %v", name, err)
		}
		for _, text := range []string{fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), fmt.Sprintf("%v", errors.Unwrap(err))} {
			if strings.Contains(text, "SECRET") || strings.Contains(text, "private-") {
				t.Errorf("%s printed %s", name, text)
			}
		}
	}
}

func TestACredentialedRedirectToAnotherPortOfATrustedHostIsRefused(t *testing.T) {
	ca := fakes.NewCA(t)
	other, otherSeen := tlsServer(t, ca, fine)
	first, _ := tlsServer(t, ca, redirectTo("https://127.0.0.1:"+port(t, other)+"/dav/"))
	_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "PROPFIND", mustURL(t, first.URL+"/"), nil, nil)
	if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "127.0.0.1"}) {
		t.Errorf("got %v", err)
	}
	if otherSeen.count() != 0 {
		t.Error("the other port was asked")
	}
}

func TestACredentialedRedirectFromPlainToHTTPSOnTheSameHostIsRefused(t *testing.T) {
	ca := fakes.NewCA(t)
	secure, secureSeen := tlsServer(t, ca, fine)
	first, _ := plainServer(t, redirectTo("https://127.0.0.1:"+port(t, secure)+"/"))
	_, err := withPassword(ca, "127.0.0.1").Send(context.Background(), "GET", mustURL(t, first.URL+"/"), nil, nil)
	if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "127.0.0.1"}) {
		t.Errorf("got %v", err)
	}
	if secureSeen.count() != 0 {
		t.Error("another origin was asked")
	}
}
