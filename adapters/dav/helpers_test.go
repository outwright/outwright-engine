// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/model"
)

var bg = context.Background()

const basic = "Basic amtAZXhhbXBsZS5vcmc6c2VjcmV0" // jk@example.org:secret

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

func startCalDAV(t *testing.T) (*davserver.CalDAV, *url.URL) {
	t.Helper()
	server := davserver.StartCalDAV(t, davserver.Options{})
	return server, server.URL("/")
}

func account(password string) Client {
	return Client{User: "jk@example.org", Password: model.NewSecret(password), Hosts: []string{"127.0.0.1"}}
}

func calDAV(context *url.URL) *CalDAV { return NewCalDAV(account("secret"), context) }

func calEvent(uid, start, rule string) []byte {
	recurrence := ""
	if rule != "" {
		recurrence = "RRULE:" + rule + "\r\n"
	}
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\n" +
		"DTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\n" + recurrence + "SUMMARY:" + uid + "\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
}

func plainEvent(uid string) []byte { return calEvent(uid, "20260315T100000Z", "") }

func year(y int) time.Time { return time.Unix(int64(float64(y-1970)*365.25*86_400), 0) }

func base(u *url.URL) string { return path.Base(u.Path) }

func names[T any](items []T, href func(T) *url.URL) []string {
	var out []string
	for _, item := range items {
		out = append(out, base(href(item)))
	}
	slices.Sort(out)
	return out
}

func keyNames(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, path.Base(k))
	}
	slices.Sort(out)
	return out
}

func resourceHref(r Resource) *url.URL { return r.Href }

func changeHref(c Change) *url.URL { return c.Href }

func itself(u *url.URL) *url.URL { return u }

func reports(requests []davserver.Request) int {
	n := 0
	for _, r := range requests {
		if r.Method == "REPORT" {
			n++
		}
	}
	return n
}

func hrefsOf(t *testing.T, etags map[string]string) []*url.URL {
	t.Helper()
	var out []*url.URL
	for k := range etags {
		out = append(out, mustURL(t, k))
	}
	return out
}

func checkOffDomain(t *testing.T, requests []davserver.Request, err error, wellKnown string) {
	t.Helper()
	if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "other.example.net"}) {
		t.Errorf("got %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("jk@example.org:secret"))
	var paths []string
	for _, r := range requests {
		paths = append(paths, r.Path)
		if r.Authorization != want {
			t.Errorf("%s with %q", r.Path, r.Authorization)
		}
	}
	if !slices.Equal(paths, []string{wellKnown, "/hop/"}) {
		t.Errorf("asked %v", paths)
	}
}

func startCardDAV(t *testing.T, o davserver.Options) (*davserver.CardDAV, *url.URL) {
	t.Helper()
	server := davserver.StartCardDAV(t, o)
	return server, server.URL("/")
}

func cardDAV(context *url.URL, password string) *CardDAV {
	return NewCardDAV(account(password), context)
}

func vcard(uid, name string) string {
	return "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:" + name + "\r\nEND:VCARD\r\n"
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

// serve is a server answering every request with response, and the requests it got.
func serve(t *testing.T, response httpserver.Response) (string, func() []httpserver.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen []httpserver.Request
	server := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r)
		return response
	})
	return server.URL + "/feed/calendar.ics", func() []httpserver.Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]httpserver.Request(nil), seen...)
	}
}

func parse(t *testing.T, xml string) Multistatus {
	t.Helper()
	status, err := ParseMultistatus(strings.NewReader(xml))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	return status
}
