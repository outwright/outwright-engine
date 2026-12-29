// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package doh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// seen is what a fake DoH server was asked.
type seen struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (s *seen) add(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Clone(context.Background()))
}

func (s *seen) all() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.requests...)
}

// serve answers every request with status and body, and records it.
func serve(t *testing.T, status int, body string) (*seen, string) {
	t.Helper()
	log := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r)
		w.Header().Set("Content-Type", "application/dns-json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return log, srv.URL + "/dns-query"
}

// cookieJar offers a cookie for every request, which must never be sent.
type cookieJar struct{}

func (cookieJar) SetCookies(*url.URL, []*http.Cookie) {}
func (cookieJar) Cookies(*url.URL) []*http.Cookie {
	return []*http.Cookie{{Name: "tracking", Value: "owner"}}
}

// TestResolver is a resolver against fake DNS-over-HTTPS servers on loopback: what it asks, what it
// reads of the answer, what is no answer, and what is an error.
func TestResolver(t *testing.T) {
	ctx := context.Background()
	const srvAnswer = `{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}]}`

	if !t.Run("a request carries only the name and the type, and the answer is read for its own type", func(t *testing.T) {
		log, endpoint := serve(t, 200, `{"Status":0,"Answer":[
		  {"type":33,"data":"10 5 993 mail.example.org."},{"type":5,"data":"other.example.org."},
		  {"type":33,"data":"x y z"},{"type":33,"data":"1 1 99999 big.example.org."},
		  {"type":15,"data":"10 Mail.Example.org."},{"type":15,"data":"x"},{"type":15,"data":"20 a b"},{"type":15,"data":"0 ."}]}`)
		r := newResolver(&http.Client{Jar: cookieJar{}}, endpoint)
		srvs, err := r.SRV(ctx, "_imaps._tcp.example.org")
		if err != nil || len(srvs) != 1 || srvs[0] != (SRV{Target: "mail.example.org.", Port: 993, Priority: 10}) {
			t.Fatalf("SRV = %+v, %v", srvs, err)
		}
		mxs, err := r.MX(ctx, "example.org")
		if err != nil || len(mxs) != 1 || mxs[0] != (MX{Host: "mail.example.org", Preference: 10}) {
			t.Fatalf("MX = %+v, %v", mxs, err)
		}
		reqs := log.all()
		if len(reqs) != 2 {
			t.Fatalf("%d requests", len(reqs))
		}
		for i, want := range []url.Values{{"name": {"_imaps._tcp.example.org"}, "type": {"SRV"}}, {"name": {"example.org"}, "type": {"MX"}}} {
			q := reqs[i].URL.Query()
			if reqs[i].Method != http.MethodGet || reqs[i].URL.Path != "/dns-query" || len(q) != 2 || q.Get("name") != want.Get("name") || q.Get("type") != want.Get("type") {
				t.Errorf("request %d: %s %s %v", i, reqs[i].Method, reqs[i].URL.Path, q)
			}
			if reqs[i].Header.Get("Cookie") != "" || reqs[i].Header.Get("Accept-Language") != "" || reqs[i].Header.Get("User-Agent") != "Outwright" {
				t.Errorf("request %d carries more than it should: %v", i, reqs[i].Header)
			}
		}
		// Not JSON, and an error status of DNS's own, are no records.
		for _, body := range []string{"not json", `{"Status":2}`} {
			_, endpoint := serve(t, 200, body)
			if got, err := newResolver(nil, endpoint).SRV(ctx, "_imaps._tcp.example.org"); err != nil || len(got) != 0 {
				t.Errorf("%s: %+v, %v", body, got, err)
			}
		}
		if r, ok := Cloudflare(nil).(*resolver); !ok {
			t.Error("Cloudflare is not the JSON resolver")
		} else if u, err := url.Parse(r.endpoint); err != nil || u.Scheme != "https" || u.Host != "cloudflare-dns.com" || u.Path != "/dns-query" {
			t.Errorf("endpoint %q", r.endpoint)
		}
		parseDoHAnswerSeeds(t, func(data []byte) { checkParseDoHAnswer(t, data) })
	}) {
		return
	}

	if !t.Run("a name that is no host name is not asked", func(t *testing.T) {
		log, endpoint := serve(t, 200, `{}`)
		for _, name := range []string{"a b\r\n", "", "-x.example", "a..example"} {
			if got, err := newResolver(nil, endpoint).SRV(ctx, name); err != nil || len(got) != 0 {
				t.Errorf("%q: %+v, %v", name, got, err)
			}
		}
		if n := len(log.all()); n != 0 {
			t.Errorf("%d requests sent", n)
		}
		for name, want := range map[string]bool{
			"example.org": true, "_imaps._tcp.example.org": false, "a-b.example": true, "-a.example": false, "a-.example": false,
			"a..example": false, "": false, "exa mple.org": false, "b.example\r\nX": false, strings.Repeat("a", 64) + ".example": false,
			strings.Repeat("a.", 127) + "ab": false, "127.0.0.1": true, "bücher.example": false,
		} {
			if got := IsHostName(name, false); got != want {
				t.Errorf("IsHostName(%q) = %v", name, got)
			}
		}
		if !IsHostName("_imaps._tcp.example.org", true) {
			t.Error("a service label with underscores is refused")
		}
	}) {
		return
	}

	if !t.Run("what is no answer is empty and no error", func(t *testing.T) {
		// A non-200, a redirect, an unreachable server, and an answer past its size or its records.
		_, failing := serve(t, 500, srvAnswer)
		_, target := serve(t, 200, srvAnswer)
		redirecting := httptest.NewServer(http.RedirectHandler(target+"?name=_imaps._tcp.example.org&type=SRV", http.StatusFound))
		t.Cleanup(redirecting.Close)
		gone := httptest.NewServer(http.NotFoundHandler())
		goneURL := gone.URL + "/dns-query"
		gone.Close()
		for name, endpoint := range map[string]string{"a 500": failing, "a redirect": redirecting.URL + "/dns-query", "an unreachable server": goneURL} {
			if got, err := newResolver(nil, endpoint).SRV(ctx, "_imaps._tcp.example.org"); err != nil || len(got) != 0 {
				t.Errorf("%s: %+v, %v", name, got, err)
			}
		}
		_, big := serve(t, 200, `{"Status":0,"Answer":[{"type":33,"data":"0 0 993 mail.example.org."}],"pad":"`+strings.Repeat("x", 2<<10)+`"}`)
		small := newResolver(nil, big)
		small.limits = limits{bytes: 1 << 10, records: maxRecords}
		if got, err := small.SRV(ctx, "_imaps._tcp.example.org"); err != nil || len(got) != 0 {
			t.Errorf("an answer past its size: %+v, %v", got, err)
		}
		var five strings.Builder
		five.WriteString(`{"Status":0,"Answer":[`)
		for i := range 5 {
			if i > 0 {
				five.WriteString(",")
			}
			five.WriteString(`{"type":33,"data":"0 0 993 mail.example.org."}`)
		}
		five.WriteString(`]}`)
		_, many := serve(t, 200, five.String())
		few := newResolver(nil, many)
		few.limits = limits{bytes: maxBytes, records: 3}
		if got, err := few.SRV(ctx, "_imaps._tcp.example.org"); err != nil || len(got) != 3 {
			t.Errorf("five records with room for three: %d, %v", len(got), err)
		}
		// An ended context is its error.
		ended, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := newResolver(nil, target).SRV(ended, "_imaps._tcp.example.org"); err == nil {
			t.Error("no error for an ended context")
		}
	}) {
		return
	}

	t.Run("a CNAME is found, not found, or an error", func(t *testing.T) {
		log, endpoint := serve(t, 200, `{"Status":0,"Answer":[{"type":5,"data":"WKD.Keys.OpenPGP.org."},{"type":1,"data":"1.2.3.4"}]}`)
		name, found, err := newResolver(nil, endpoint).CNAME(ctx, "openpgpkey.example.org")
		if err != nil || !found || name != "wkd.keys.openpgp.org" {
			t.Errorf("name %q, found %v, err %v", name, found, err)
		}
		if reqs := log.all(); len(reqs) != 1 || reqs[0].URL.Query().Get("type") != "CNAME" || reqs[0].URL.Query().Get("name") != "openpgpkey.example.org" {
			t.Errorf("requests = %v", reqs)
		}
		// A host with addresses only, and one that does not exist, have none: no error.
		for _, body := range []string{`{"Status":0,"Answer":[{"type":1,"data":"1.2.3.4"}]}`, `{"Status":0}`, `{"Status":3}`, `{"Status":0,"Answer":[{"type":5,"data":"."}]}`} {
			_, endpoint := serve(t, 200, body)
			if name, found, err := newResolver(nil, endpoint).CNAME(ctx, "openpgpkey.example.org"); err != nil || found || name != "" {
				t.Errorf("%s: name %q, found %v, err %v", body, name, found, err)
			}
		}
		// A lookup that failed is an error, so a caller can tell it from none.
		gone := httptest.NewServer(http.NotFoundHandler())
		goneURL := gone.URL
		gone.Close()
		_, serverError := serve(t, 503, "")
		_, servfail := serve(t, 200, `{"Status":2}`)
		_, html := serve(t, 200, `<html>`)
		_, big := serve(t, 200, `{"Status":0,"pad":"`+strings.Repeat("x", 2<<10)+`"}`)
		for name, endpoint := range map[string]string{"server error": serverError, "SERVFAIL": servfail, "not JSON": html, "unreachable": goneURL} {
			if _, found, err := newResolver(nil, endpoint).CNAME(ctx, "openpgpkey.example.org"); err == nil || found {
				t.Errorf("%s: found %v, err %v", name, found, err)
			}
		}
		oversized := newResolver(nil, big)
		oversized.limits = limits{bytes: 1 << 10, records: maxRecords}
		if _, found, err := oversized.CNAME(ctx, "openpgpkey.example.org"); err == nil || found {
			t.Errorf("oversized: found %v, err %v", found, err)
		}
		if _, _, err := newResolver(nil, "http://127.0.0.1:1/").CNAME(ctx, "not a host"); err == nil {
			t.Error("a name that is not a host can't be looked up")
		}
		// Records past the cap are not looked at.
		_, endpoint = serve(t, 200, `{"Status":0,"Answer":[{"type":1,"data":"1.2.3.4"},{"type":1,"data":"1.2.3.4"},{"type":1,"data":"1.2.3.4"},{"type":5,"data":"wkd.keys.openpgp.org."}]}`)
		capped := newResolver(nil, endpoint)
		capped.limits = limits{bytes: maxBytes, records: 3}
		if _, found, err := capped.CNAME(ctx, "openpgpkey.example.org"); err != nil || found {
			t.Errorf("past the record cap: found %v, err %v", found, err)
		}
	})
}
