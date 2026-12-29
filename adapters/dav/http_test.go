// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// notSent is a transport that never sent the request: the server's pause ended it.
type notSent struct{ cause error }

func (n notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, n.cause)
}

// The HTTP layer: the well-known probe, feeds, redirects by hand with the credential only to its
// hosts, and answers bounded in size (the limit set small).
func TestHTTPFeedsAndRedirects(t *testing.T) {
	ca := fakes.NewCA(t)

	step(t, "the well-known probe tells no answer from none, which failures are answers, and finds the context", func(t *testing.T) {
		website := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(website.Close)
		at := mustURL(t, website.URL+"/.well-known/carddav")
		if _, ok, answered := ProbeWellKnown(bg, nil, at); ok || !answered {
			t.Errorf("a 404: ok %v answered %v", ok, answered)
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		gone := &url.URL{Scheme: "http", Host: l.Addr().String(), Path: "/.well-known/carddav"}
		_ = l.Close()
		if _, ok, answered := ProbeWellKnown(bg, nil, gone); ok || !answered {
			t.Errorf("the connection refused: ok %v answered %v", ok, answered)
		}
		cancelled, cancel := context.WithCancel(bg)
		cancel()
		if _, ok, answered := ProbeWellKnown(cancelled, nil, at); ok || answered {
			t.Errorf("cut short: ok %v answered %v", ok, answered)
		}
		for _, c := range []struct {
			name     string
			dial     error
			answered bool
		}{
			{"no such host", &net.DNSError{Err: "no such host", Name: "dav.example.org", IsNotFound: true}, false},
			{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
			{"a DNS failure that may pass", &net.DNSError{Err: "server misbehaving", Name: "dav.example.org", IsTemporary: true}, false},
			{"a DNS timeout", &net.DNSError{Err: "i/o timeout", Name: "dav.example.org", IsTimeout: true}, false},
			{"timed out", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, false},
			{"host unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, false},
			{"network unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, false},
		} {
			dial := c.dial
			h := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, dial }}}
			if _, ok, answered := ProbeWellKnown(bg, h, &url.URL{Scheme: "https", Host: "dav.example.org", Path: "/.well-known/carddav"}); ok || answered != c.answered {
				t.Errorf("%s: ok %v answered %v", c.name, ok, answered)
			}
		}
		untrusted := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(untrusted.Close)
		hop := httptest.NewServer(http.RedirectHandler(untrusted.URL+"/dav/", http.StatusMovedPermanently))
		t.Cleanup(hop.Close)
		for name, u := range map[string]string{"a certificate not trusted": untrusted.URL, "a redirect to one": hop.URL} {
			if _, ok, answered := ProbeWellKnown(bg, nil, mustURL(t, u+"/.well-known/carddav")); ok || !answered {
				t.Errorf("%s: ok %v answered %v", name, ok, answered)
			}
		}
		server, context := startCardDAV(t, davserver.Options{})
		found, ok, _ := ProbeWellKnown(bg, nil, context.JoinPath(".well-known/carddav"))
		if !ok || found.Path != "/principals/jk/" {
			t.Errorf("found %v %v", found, ok)
		}
		requests := server.Requests()
		if len(requests) != 2 {
			t.Errorf("%+v", requests)
		}
		for _, r := range requests {
			if r.Authorization != "" {
				t.Errorf("%s sent %q", r.Path, r.Authorization)
			}
		}
	})

	step(t, "a feed comes with its validators, sends conditional headers, maps its statuses and normalises its address", func(t *testing.T) {
		body := fakes.WorkFeed()
		address, _ := serve(t, httpserver.Response{Status: 200, Body: body, Header: map[string]string{"ETag": `"a"`, "Last-Modified": "Wed, 11 Nov 2026 10:00:00 GMT"}})
		answer, err := FeedClient{}.Fetch(bg, mustURL(t, address), "", "")
		if err != nil || answer.Unchanged || !bytes.Equal(answer.Body, body) || answer.ETag != `"a"` || answer.LastModified != "Wed, 11 Nov 2026 10:00:00 GMT" {
			t.Errorf("%+v %v", answer, err)
		}
		address, seen := serve(t, httpserver.Response{Status: 304})
		answer, err = FeedClient{}.Fetch(bg, mustURL(t, address), `"a"`, "x")
		requests := seen()
		if err != nil || !answer.Unchanged || len(requests) != 1 || requests[0].Header.Get("If-None-Match") != `"a"` ||
			requests[0].Header.Get("If-Modified-Since") != "x" || requests[0].Header.Get("Authorization") != "" {
			t.Errorf("%+v %v %+v", answer, err, requests)
		}
		for status, want := range map[int]error{401: ErrUnauthorized, 403: ErrUnauthorized, 404: ErrNotFound, 410: ErrNotFound, 500: &Error{Kind: KindStatus, Status: 500}} {
			address, _ := serve(t, httpserver.Response{Status: status})
			if _, err := (FeedClient{}).Fetch(bg, mustURL(t, address), "", ""); !errors.Is(err, want) {
				t.Errorf("%d: %v", status, err)
			}
		}
		address, _ = serve(t, httpserver.Response{Status: 302, Header: map[string]string{"Location": "http://example.org/c.ics"}})
		if _, err := (FeedClient{}).Fetch(bg, mustURL(t, address), "", ""); !errors.Is(err, ErrPlainRefused) {
			t.Errorf("a redirect to plain: %v", err)
		}
		for text, want := range map[string]string{
			" webcal://example.org/c.ics\n":              "https://example.org/c.ics",
			"https://example.org/owa/\n  calendar/c.ics": "https://example.org/owa/calendar/c.ics",
			"WEBCAL://example.org/c.ics":                 "https://example.org/c.ics",
			"http://127.0.0.1:8080/c.ics":                "http://127.0.0.1:8080/c.ics",
		} {
			if got, ok := FeedAddress(text); !ok || got.String() != want {
				t.Errorf("%q: %v", text, got)
			}
		}
		for _, bad := range []string{"http://example.org/c.ics", "ftp://example.org/c.ics", "", "https://", "example.org/c.ics"} {
			if got, ok := FeedAddress(bad); ok {
				t.Errorf("%q: %v", bad, got)
			}
		}
	})

	step(t, "a redirect keeps the credential only within the host, and plain HTTP goes only to loopback", func(t *testing.T) {
		other, otherSeen := tlsServer(t, ca, fine)
		first, firstSeen := tlsServer(t, ca, redirectTo("https://localhost:"+port(t, other)+"/dav/"))
		_, err := withPassword(ca, "127.0.0.1").Send(bg, "PROPFIND", mustURL(t, first.URL+"/"), nil, nil)
		if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "localhost"}) || otherSeen.count() != 0 || firstSeen.auth[0] != basic {
			t.Errorf("another host: %v, asked %d, trusted host got %q", err, otherSeen.count(), firstSeen.auth[0])
		}
		within, s := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/a":
				redirectTo("/b")(w, r)
			case "/b":
				w.Header().Set("Location", "https://localhost:"+r.Host[strings.LastIndexByte(r.Host, ':')+1:]+"/c")
				w.WriteHeader(http.StatusPermanentRedirect)
			default:
				content, _ := io.ReadAll(r.Body)
				w.WriteHeader(207)
				_, _ = w.Write(content)
			}
		})
		reply, err := withPassword(ca, "127.0.0.1", "localhost").Send(bg, "PROPFIND", mustURL(t, within.URL+"/a"), nil, []byte("body"))
		if err != nil || reply.Status != 207 || string(reply.Body) != "body" || reply.URL.Path != "/c" ||
			fmt.Sprint(s.paths) != fmt.Sprint([]string{"PROPFIND /a", "PROPFIND /b", "PROPFIND /c"}) || fmt.Sprint(s.auth) != fmt.Sprint([]string{basic, basic, basic}) {
			t.Errorf("within the host: %v %d %q %v %v", err, reply.Status, reply.Body, s.paths, s.auth)
		}
		post, ps := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/post" {
				w.Header().Set("Location", "/result")
				w.WriteHeader(http.StatusSeeOther)
				return
			}
			content, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "%d", len(content))
		})
		if reply, err := withPassword(ca, "127.0.0.1").Send(bg, "POST", mustURL(t, post.URL+"/post"), nil, []byte("data")); err != nil || string(reply.Body) != "0" || ps.paths[1] != "GET /result" {
			t.Errorf("a 303: %v %q %v", err, reply.Body, ps.paths)
		}
		anywhere, anywhereSeen := tlsServer(t, ca, fine)
		hop, _ := tlsServer(t, ca, redirectTo("https://localhost:"+port(t, anywhere)+"/feed.ics"))
		bare := &Client{HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()})}
		if reply, err := bare.Send(bg, "GET", mustURL(t, hop.URL+"/"), nil, nil); err != nil || string(reply.Body) != "fine" || anywhereSeen.auth[0] != "" {
			t.Errorf("without a credential a redirect goes anywhere: %v", err)
		}
		plain, plainSeen := plainServer(t, fine)
		toPlain, _ := tlsServer(t, ca, redirectTo(plain.URL+"/"))
		for _, c := range []*Client{withPassword(ca, "127.0.0.1"), bare} {
			if _, err := c.Send(bg, "GET", mustURL(t, toPlain.URL+"/"), nil, nil); !errors.Is(err, ErrPlainRefused) {
				t.Errorf("HTTPS to HTTP: %v", err)
			}
		}
		if plainSeen.count() != 0 {
			t.Error("the plain server was asked")
		}
		c := &Client{User: "jk@example.org", Password: model.NewSecret("secret"), Hosts: []string{"dav.example.org"}}
		for _, text := range []string{"http://dav.example.org/", "http://127.example.org/", "http://127.0.0.1.example.org/", "http://localhost.example.org/", "ftp://127.0.0.1/", "https:///x"} {
			if _, err := c.Send(bg, "GET", mustURL(t, text), nil, nil); !errors.Is(err, ErrPlainRefused) {
				t.Errorf("%s: %v", text, err)
			}
		}
		for text, want := range map[string]bool{"http://[0:0:0:0:0:0:0:1]/dav": true, "http://[::1]/dav": true, "http://127.9.9.9/dav": true,
			"http://localhost./dav": true, "http://127.example.org/dav": false} {
			if got := schemeAllowed(mustURL(t, text)); got != want {
				t.Errorf("%s: %v, want %v", text, got, want)
			}
		}
		loop, loopSeen := tlsServer(t, ca, redirectTo("/again"))
		if _, err := withPassword(ca, "127.0.0.1").Send(bg, "GET", mustURL(t, loop.URL+"/"), nil, nil); !errors.Is(err, &Error{Kind: KindStatus, Status: http.StatusFound}) || loopSeen.count() != MaxRedirects+1 {
			t.Errorf("too many redirects: %v after %d", err, loopSeen.count())
		}
		samePort, _ := tlsServer(t, ca, fine)
		toPort, _ := tlsServer(t, ca, redirectTo("https://127.0.0.1:"+port(t, samePort)+"/dav/"))
		if _, err := withPassword(ca, "127.0.0.1").Send(bg, "PROPFIND", mustURL(t, toPort.URL+"/"), nil, nil); !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "127.0.0.1"}) {
			t.Errorf("another port of a trusted host: %v", err)
		}
		secure, secureSeen := tlsServer(t, ca, fine)
		fromPlain, _ := plainServer(t, redirectTo("https://127.0.0.1:"+port(t, secure)+"/"))
		if _, err := withPassword(ca, "127.0.0.1").Send(bg, "GET", mustURL(t, fromPlain.URL+"/"), nil, nil); !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "127.0.0.1"}) || secureSeen.count() != 0 {
			t.Errorf("plain to HTTPS on the same host: %v", err)
		}
		var reached atomic.Int32
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1) }))
		t.Cleanup(elsewhere.Close)
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(redirecting.Close)
		own := Client{HTTP: &http.Client{}, User: "anna", Password: model.NewSecret("the-password"), Hosts: []string{"127.0.0.1"}}
		if _, err := own.Send(bg, "PROPFIND", mustURL(t, redirecting.URL+"/dav/"), nil, nil); err == nil || reached.Load() != 0 {
			t.Errorf("a DAV request follows only its own redirect rules: %v, %d reached", err, reached.Load())
		}
	})

	step(t, "an answer past the limit is cut off and the connection closed, a cancelled or expired call ends, and a never-sent request is the server asking to wait", func(t *testing.T) {
		const limit = 8 << 10
		chunk := make([]byte, limit)
		closed := make(chan struct{}, 2)
		streaming, _ := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(chunk)
			_, _ = w.Write(chunk)
			w.(http.Flusher).Flush()
			wait.Never(r.Context())
			closed <- struct{}{}
		})
		declared, _ := tlsServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(100*limit))
			_, _ = w.Write(chunk)
		})
		c := withPassword(ca, "127.0.0.1")
		c.Limits.MaxResponseBytes = limit
		for name, server := range map[string]*httptest.Server{"streamed": streaming, "declared": declared} {
			wait.Returns(t, "the call ends: "+name, func() {
				if _, err := c.Send(bg, "GET", mustURL(t, server.URL+"/"), nil, nil); !errors.Is(err, ErrTooLarge) {
					t.Errorf("%s: %v", name, err)
				}
			})
		}
		wait.Recv(t, "the client closes the connection it stopped reading", closed)

		quiet, _ := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) { wait.Never(r.Context()) })
		runOut := make(chan struct{})
		slow := withPassword(ca, "127.0.0.1")
		slow.HTTP = NewHTTPClient(lineconn.Options{RootCAs: ca.Pool(), RunOut: runOut})
		ended := make(chan error, 1)
		go func() {
			_, err := slow.Send(bg, "GET", mustURL(t, quiet.URL+"/"), nil, nil)
			ended <- err
		}()
		close(runOut)
		if err := wait.Recv(t, "the call ends when its wait runs out", ended); !errors.Is(err, ErrNet) {
			t.Errorf("a server that never answers: %v", err)
		}
		cancelled, stop := context.WithCancel(bg)
		stop()
		if _, err := withPassword(ca, "127.0.0.1").Send(cancelled, "GET", mustURL(t, quiet.URL+"/"), nil, nil); !errors.Is(err, ErrNet) || !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled call: %v", err)
		}
		pause := &Client{HTTP: &http.Client{Transport: notSent{context.DeadlineExceeded}}}
		_, err := pause.Send(bg, "PROPFIND", mustURL(t, "https://dav.example.org/cal/"), nil, nil)
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindStatus || e.Status != http.StatusTooManyRequests {
			t.Errorf("a request never sent: %v", err)
		}
		pause = &Client{HTTP: &http.Client{Transport: notSent{context.Canceled}}}
		_, err = pause.Send(cancelled, "PROPFIND", mustURL(t, "https://dav.example.org/cal/"), nil, nil)
		if !errors.Is(err, context.Canceled) || (errors.As(err, &e) && e.Kind == KindStatus) {
			t.Errorf("a request cancelled in a pause: %v", err)
		}
		untrusted, reached := fakes.UntrustedHTTPS(t)
		for _, c := range []struct {
			name, host string
			want       error
		}{{"untrusted", untrusted, ErrCertificate}, {"unknown host", fakes.UnknownHost, ErrUnknownHost}, {"refused port", fakes.RefusedPort(t), ErrNet}} {
			client := Client{HTTP: NewHTTPClient(lineconn.Options{Dial: fakes.Dial})}
			if _, err := client.Send(bg, http.MethodGet, &url.URL{Scheme: "https", Host: c.host, Path: "/"}, nil, nil); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		if reached() != 0 {
			t.Error("the request went to a server not verified")
		}
	})

	step(t, "credentials: a bearer token goes instead of a password, header values lose line breaks, 401 is asked once, nothing prints", func(t *testing.T) {
		var got http.Header
		server, s := tlsServer(t, ca, func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Clone()
			fine(w, r)
		})
		token := &Client{HTTP: NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()}), User: "jk@example.org", Token: model.NewSecret("tok"), Hosts: []string{"127.0.0.1"}}
		if _, err := token.Send(bg, "GET", mustURL(t, server.URL+"/"), nil, nil); err != nil || s.auth[0] != "Bearer tok" {
			t.Errorf("%v %q", err, s.auth)
		}
		token.Token = model.NewSecret("t1\r\nX-Evil: 1\x00")
		if _, err := token.Send(bg, "GET", mustURL(t, server.URL+"/"), map[string]string{"If-Match": "\"a\"\r\nX-Evil: 1\x00"}, nil); err != nil ||
			got.Get("X-Evil") != "" || got.Get("Authorization") != "Bearer t1X-Evil: 1" || got.Get("If-Match") != `"a"X-Evil: 1` {
			t.Errorf("a line break sends no extra header: %v %v", err, got)
		}
		asked, askedSeen := tlsServer(t, ca, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		if reply, err := withPassword(ca, "127.0.0.1").Send(bg, "GET", mustURL(t, asked.URL+"/"), nil, nil); err != nil || reply.Status != 401 || askedSeen.count() != 1 {
			t.Errorf("%v %d after %d", err, reply.Status, askedSeen.count())
		}
		c := Client{User: "jk@example.org", Password: model.NewSecret("hunter2-secret"), Token: model.NewSecret("hunter2-token")}
		for _, text := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%v", &c)} {
			if strings.Contains(text, "hunter2") {
				t.Errorf("printed %s", text)
			}
		}
		const private = "https://127.0.0.1:1/calendar/ical/private-SECRETTOKEN/basic.ics?key=SECRET2"
		_, feedErr := FeedClient{}.Fetch(bg, mustURL(t, private), "", "")
		_, calErr := calDAV(mustURL(t, private)).Calendars(bg)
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
		refusal := []byte(`<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:allowed-attendee-scheduling-object-change/></D:error>`)
		for _, c := range []struct {
			status int
			body   []byte
			want   error
		}{{204, nil, nil}, {401, nil, ErrUnauthorized}, {404, nil, ErrNotFound}, {412, nil, ErrPreconditionFailed}, {500, nil, &Error{Kind: KindStatus, Status: 500}},
			{403, refusal, ErrAttendeeChangeRefused}, {412, refusal, ErrAttendeeChangeRefused}, {403, nil, &Error{Kind: KindStatus, Status: 403}}} {
			if err := check(Reply{Status: c.status, Body: c.body}); c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("status %d: %v", c.status, err)
			}
		}
		base := mustURL(t, "https://dav.example.org/books/b1/")
		for text, want := range map[string]bool{"https://DAV.example.org.:443/x": true, "/x": true, "http://dav.example.org/x": false,
			"https://dav.example.org:8443/x": false, "https://evil.example.net/x": false} {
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
	})

	step(t, "a multistatus is read into responses, propstats, colour and components, and held to its caps", func(t *testing.T) {
		status := parse(t, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:CS="http://calendarserver.org/ns/" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:I="http://apple.com/ns/ical/">
  <D:response><D:href>/books/work/</D:href>
    <D:propstat><D:prop><D:displayname>Work &amp; friends</D:displayname>
      <D:current-user-principal><D:href>/principals/jk/</D:href></D:current-user-principal>
      <I:calendar-color>#D04A2FFF</I:calendar-color>
      <C:supported-calendar-component-set><C:comp name="VEVENT"/><C:comp name="VTODO"/></C:supported-calendar-component-set>
    </D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
    <D:propstat><D:prop><CS:getctag/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>
  </D:response>
  <D:response><D:href>/books/work/gone.vcf</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>
  <D:sync-token>http://example.org/sync/7</D:sync-token>
</D:multistatus>`)
		if len(status.Responses) != 2 || status.SyncToken != "http://example.org/sync/7" {
			t.Fatalf("%d responses, token %q", len(status.Responses), status.SyncToken)
		}
		first := status.Responses[0]
		name, _ := first.Property(davName("displayname"))
		principal, _ := first.Property(davName("current-user-principal"))
		colour, _ := first.Property(QName{NSAppleICal, "calendar-color"})
		components, _ := first.Property(calDAVName("supported-calendar-component-set"))
		var statuses []int
		for _, p := range first.Propstats {
			statuses = append(statuses, p.Status)
		}
		if _, hasCtag := first.Property(QName{NSCalendarServer, "getctag"}); first.Href != "/books/work/" || name.Text != "Work & friends" || !slices.Equal(principal.Hrefs, []string{"/principals/jk/"}) ||
			colour.Text != "#D04A2FFF" || !slices.Equal(components.NameAttributes, []string{"VEVENT", "VTODO"}) || hasCtag || !slices.Equal(statuses, []int{200, 404}) {
			t.Errorf("first %+v", first)
		}
		if second := status.Responses[1]; second.Href != "/books/work/gone.vcf" || second.Status != 404 || len(second.Propstats) != 0 {
			t.Errorf("second %+v", second)
		}
		raw := parse(t, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/a</d:href>`+
			"<d:propstat><d:prop><c:address-data>BEGIN:VCARD&#13;\nEND:VCARD&#13;\n  </c:address-data><d:getetag> \"1\" </d:getetag>"+
			`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		data, _ := raw.Responses[0].Property(cardDAVName("address-data"))
		if etag, _ := raw.Responses[0].Property(davName("getetag")); data.Raw != "BEGIN:VCARD\r\nEND:VCARD\r\n  " || etag.Text != `"1"` {
			t.Errorf("raw %q, etag %q", data.Raw, etag.Text)
		}
		for _, xml := range []string{"", `<d:error xmlns:d="DAV:"/>`, `<multistatus/>`, "not xml"} {
			if _, err := ParseMultistatus(strings.NewReader(xml)); !errors.Is(err, ErrMalformed) {
				t.Errorf("%q: %v", xml, err)
			}
		}
		for line, want := range map[string]int{"HTTP/1.1 404 Not Found": 404, "HTTP/1.1 207": 207, "HTTP/1.1 99 x": 0, "HTTP/1.1 1000 x": 0, "404": 0, "": 0, "HTTP/1.1 abc": 0} {
			if got := statusCode(line); got != want {
				t.Errorf("%q: %d", line, got)
			}
		}
		for name, data := range map[string][]byte{"utf-8": []byte(laughs), "utf-16": utf16LE(laughs),
			"undeclared": []byte(`<d:multistatus xmlns:d="DAV:"><d:sync-token>&c;</d:sync-token></d:multistatus>`)} {
			if _, err := ParseMultistatus(bytes.NewReader(data)); !errors.Is(err, ErrMalformed) {
				t.Errorf("entities are never expanded, %s: %v", name, err)
			}
		}

		limits := DefaultLimits()
		limits.MaxXMLDepth, limits.MaxResponses, limits.MaxResponseBytes, limits.MaxXMLTokens, limits.MaxNameAttributes = 16, 5, 1<<10, 40, 3
		read := func(xml string) error { _, err := ParseMultistatusWith(strings.NewReader(xml), limits); return err }
		if err := read(`<d:multistatus xmlns:d="DAV:"><d:response>` + strings.Repeat("<d:prop>", 20)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("deep nesting: %v", err)
		}
		responses := func(n int) string {
			return `<d:multistatus xmlns:d="DAV:">` + strings.Repeat("<d:response><d:href>/x</d:href></d:response>", n) + `</d:multistatus>`
		}
		if err := read(responses(5)); err != nil {
			t.Errorf("at the response cap: %v", err)
		}
		if err := read(responses(6)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past it: %v", err)
		}
		if err := read(`<d:multistatus xmlns:d="DAV:"><d:sync-token>` + strings.Repeat("a", 1<<10) + `</d:sync-token></d:multistatus>`); !errors.Is(err, ErrTooLarge) {
			t.Errorf("an answer past the size cap: %v", err)
		}
		if err := read(`<d:multistatus xmlns:d="DAV:"><d:response><d:href>/a</d:href><d:propstat><d:prop><d:x>` + strings.Repeat("<y/>", 40) + `</d:x></d:prop></d:propstat></d:response></d:multistatus>`); !errors.Is(err, ErrTooLarge) {
			t.Errorf("too many tokens: %v", err)
		}
		limits.MaxXMLTokens = 4_000
		comps := strings.Repeat(`<c:comp name="VEVENT"/>`, limits.MaxNameAttributes+1)
		capped, err := ParseMultistatusWith(strings.NewReader(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/a/</d:href>`+
			`<d:propstat><d:prop><c:supported-calendar-component-set>`+comps+`</c:supported-calendar-component-set></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`), limits)
		p, ok := capped.Responses[0].Property(calDAVName("supported-calendar-component-set"))
		if err != nil || !ok || len(p.NameAttributes) != limits.MaxNameAttributes {
			t.Errorf("%d names, %v", len(p.NameAttributes), err)
		}
		server, _ := startCardDAV(t, davserver.Options{})
		book := server.AddBook("Work", false)
		for i := range 4 {
			server.PutCard(vcard("u"+strconv.Itoa(i), "N"), "u"+strconv.Itoa(i), book)
		}
		cl := account("secret")
		if changes, err := cl.changes(bg, book, "", 4); err != nil || len(changes.Changed) != 4 {
			t.Errorf("at the collection cap: %v", err)
		}
		if _, err := cl.changes(bg, book, "", 3); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past the collection cap: %v", err)
		}
		repeat, seen := plainServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`+
				`<d:response><d:href>/books/work/</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>`+
				`<d:sync-token>http://example.org/sync/1</d:sync-token></d:multistatus>`)
		})
		if _, err := (&Client{}).changes(bg, mustURL(t, repeat.URL+"/books/work/"), "", MaxCardsPerAddressBook); !errors.Is(err, ErrMalformed) || seen.count() != 2 {
			t.Errorf("a truncated answer repeating its token ends: %v after %d", err, seen.count())
		}
	})
}
