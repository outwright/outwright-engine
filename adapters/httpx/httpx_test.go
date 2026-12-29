// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/wiretime"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// TestSharedHTTPClient is a series of requests through the shared client against servers on
// loopback that answer in a script: what a client is, how an answer is read, and how a server's
// ask to wait is waited out, on pauses the test runs by hand.
func TestSharedHTTPClient(t *testing.T) {
	bg := context.Background()
	if !t.Run("what a client is", func(t *testing.T) {
		for host, want := range map[string]bool{
			"localhost": true, "LocalHost": true, "localhost.": true, "127.0.0.1": true, "127.1.2.3": true, "127.0.0.1.": false,
			"::1": true, "[::1]": true, "0:0:0:0:0:0:0:1": true, "": false, "example.org": false, "127.example.org": false,
			"128.0.0.1": false, "::2": false, "localhost.example.org": false, "127.0.0.256": false, "127.0.0": false,
		} {
			if got := IsLoopback(host); got != want {
				t.Errorf("IsLoopback(%q) = %v, want %v", host, got, want)
			}
		}
		for _, h := range []string{"localhost", "127.0.0.1", "[::1]", "example.org", "...", "["} {
			checkIsLoopback(t, h)
		}
		// A redirect comes back as the answer, whichever client is given.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }))
		defer srv.Close()
		for _, h := range []*http.Client{nil, {}, New(Config{Dial: time.Second})} {
			resp, err := NoRedirects(h).Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusFound {
				t.Errorf("status %d, want the 302", resp.StatusCode)
			}
		}
		// A proxy named in the environment is not used.
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
		if tr, ok := Base(New(Config{Dial: time.Second})).(*http.Transport); !ok || tr.Proxy != nil {
			t.Error("the client goes through a proxy")
		}
		// An answer is read within its cap, announced or not.
		answer := func(body string, length int64) *http.Response {
			return &http.Response{Body: io.NopCloser(strings.NewReader(body)), ContentLength: length}
		}
		if b, err := ReadCapped(answer("12345", -1), 5); err != nil || string(b) != "12345" {
			t.Errorf("at the cap: %q, %v", b, err)
		}
		if _, err := ReadCapped(answer("123456", -1), 5); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past the cap unannounced: %v", err)
		}
		if _, err := ReadCapped(answer("", 6), 5); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past the cap by Content-Length: %v", err)
		}
		// A Retry-After asks for its seconds or the time until its date; what is neither, or a date
		// gone by, is given with no wait.
		for value, want := range map[string]struct {
			wait  time.Duration
			given bool
		}{
			"": {0, false}, "30": {30 * time.Second, true}, " 120 ": {2 * time.Minute, true}, "-5": {0, true}, "99999999999999999999": {0, true},
			"Sun, 13 Dec 2026 10:05:00 GMT": {5 * time.Minute, true}, "Sat, 12 Dec 2026 10:00:00 GMT": {0, true}, "soon": {0, true},
			strings.Repeat("1", MaxRetryAfterText+1): {0, true},
		} {
			if wait, given := RetryAfter(value, retryNow); wait != want.wait || given != want.given {
				t.Errorf("%q: %v %v, want %v %v", value, wait, given, want.wait, want.given)
			}
			checkRetryAfter(t, value)
		}
		if wait, _ := RetryAfter("9999999999", retryNow); wait != longestRetryAfter {
			t.Errorf("a wait of centuries is %v, want a year at most", wait)
		}
		// A server is paused under its host and port, however the URL writes them.
		for raw, want := range map[string]string{
			"https://JMAP.Example.org/api": "jmap.example.org:443", "https://jmap.example.org:443/": "jmap.example.org:443",
			"http://127.0.0.1/x": "127.0.0.1:80", "http://[::1]:8080/": "[::1]:8080", "https://example.org:8443": "example.org:8443",
		} {
			u, err := url.Parse(raw)
			if err != nil || Server(u) != want {
				t.Errorf("%s: %q, want %q", raw, Server(u), want)
			}
		}
	}) {
		return
	}

	if !t.Run("a server's ask to wait is waited out", func(t *testing.T) {
		// A 429 without a time is waited for 1 s, then 2 s, the request going again each time; each
		// ask is noted by server and method alone.
		a := answer(t, []int{429, 429, 200})
		p := newPauses()
		c := New(Config{Dial: time.Second, Waits: p.Waits, Protocol: "jmap"})
		result := do(c, get(t, bg, a.server.URL+"/path?secret=1"))
		first := p.next(t)
		p.runOut(first)
		second := p.next(t)
		p.runOut(second)
		if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 200 {
			t.Fatalf("answer %v, %v", got.resp, got.err)
		}
		if first.wait != time.Second || second.wait != 2*time.Second || len(a.sent()) != 3 {
			t.Errorf("waited %v and %v, sent %d times", first.wait, second.wait, len(a.sent()))
		}
		want := retry.Note{Protocol: "jmap", Server: a.host(t), Command: "GET", Code: "429", Pause: time.Second}
		if notes := p.noted(); len(notes) != 2 || notes[0] != want || notes[1].Pause != 2*time.Second {
			t.Errorf("noted %+v", notes)
		}

		// A Retry-After is waited for as the server asks, and a 503 is waited out as a 429 is.
		b := answer(t, []int{503, 200}, http.Header{"Retry-After": {"45"}})
		p = newPauses()
		result = do(New(Config{Waits: p.Waits}), get(t, bg, b.server.URL))
		tm := p.next(t)
		p.runOut(tm)
		if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 200 || tm.wait != 45*time.Second {
			t.Fatalf("answer %v, %v, waited %v", got.resp, got.err, tm.wait)
		}
		if notes := p.noted(); len(notes) != 1 || notes[0].Code != "503" {
			t.Errorf("noted %+v", notes)
		}

		// A server that keeps asking is sent the request retry.Tries times more, and its last 429 is the answer.
		k := answer(t, []int{429})
		p = newPauses()
		result = do(New(Config{Waits: p.Waits}), get(t, bg, k.server.URL))
		for range retry.Tries {
			p.runOut(p.next(t))
		}
		if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 429 || len(k.sent()) != retry.Tries+1 {
			t.Fatalf("answer %v, %v, sent %d times", got.resp, got.err, len(k.sent()))
		}

		// Any other status is the answer, sent once.
		for _, status := range []int{404, 500} {
			o := answer(t, []int{status, 200})
			if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), get(t, bg, o.server.URL))); got.err != nil || got.resp.StatusCode != status || len(o.sent()) != 1 {
				t.Fatalf("%d: answer %v, %v, sent %d times", status, got.resp, got.err, len(o.sent()))
			}
		}
	}) {
		return
	}

	if !t.Run("what is sent again, and what is not", func(t *testing.T) {
		post := func(url, body string) *http.Request {
			req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			return req
		}
		// A POST goes again on a 429 with its whole body, and on no 503.
		a := answer(t, []int{429, 200})
		p := newPauses()
		result := do(New(Config{Waits: p.Waits}), post(a.server.URL, "the whole body"))
		p.runOut(p.next(t))
		if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 200 || !slices.Equal(a.sent(), []string{"the whole body", "the whole body"}) {
			t.Fatalf("answer %v, %v, sent %q", got.resp, got.err, a.sent())
		}
		b := answer(t, []int{503, 200}, http.Header{"Retry-After": {"5"}})
		if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), post(b.server.URL, "code=once"))); got.err != nil || got.resp.StatusCode != 503 || len(b.sent()) != 1 {
			t.Fatalf("a POST on a 503: %v, %v, sent %d times", got.resp, got.err, len(b.sent()))
		}
		// A 503 with no Retry-After repeats only what is safe to repeat.
		g := answer(t, []int{503, 200})
		gp := newPauses()
		result = do(New(Config{Waits: gp.Waits}), get(t, bg, g.server.URL))
		gp.runOut(gp.next(t))
		if got := wait.Recv(t, "the GET's answer", result); got.err != nil || got.resp.StatusCode != 200 {
			t.Fatalf("a GET on a 503: %v, %v", got.resp, got.err)
		}
		// A body that cannot be read again is not sent again.
		o := answer(t, []int{429, 200})
		once, err := http.NewRequest(http.MethodPost, o.server.URL, io.NopCloser(strings.NewReader("once")))
		if err != nil {
			t.Fatal(err)
		}
		if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), once)); got.err != nil || got.resp.StatusCode != 429 || len(o.sent()) != 1 {
			t.Fatalf("a body not readable again: %v, %v, sent %d times", got.resp, got.err, len(o.sent()))
		}
		// A kept connection the server closes as the next request goes out: a PROPFIND or REPORT
		// (safe, RFC 4918, RFC 3253) is sent again on a new one, as a GET is; a POST is not.
		for method, again := range map[string]bool{"PROPFIND": true, "REPORT": true, http.MethodGet: true, http.MethodPost: false} {
			c := closingAfterOne(t)
			client := New(Config{Waits: newPauses().Waits})
			for i := range 2 {
				req, err := http.NewRequest(method, c.url, strings.NewReader("<propfind/>"))
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if i == 1 && (err == nil) != again {
					t.Errorf("%s on a kept connection the server closed: %v, sent again %v", method, err, again)
				}
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		}
	}) {
		return
	}

	if !t.Run("a request that cannot wait", func(t *testing.T) {
		// A context that ends while the request waits to go again has the server's 429, body and all.
		a := answer(t, []int{429})
		p := newPauses()
		ctx, cancel := context.WithCancel(bg)
		result := do(New(Config{Waits: p.Waits}), get(t, ctx, a.server.URL))
		p.next(t)
		cancel()
		if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 429 || got.body != "answer" || len(a.sent()) != 1 {
			t.Fatalf("answer %v, %q, %v", got.resp, got.body, got.err)
		}
		// A deadline sooner than the pause has the 429 at once.
		b := answer(t, []int{429, 200}, http.Header{"Retry-After": {"3600"}})
		short := deadlineIn{bg, time.Now().Add(time.Hour / 2)}
		if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), get(t, short, b.server.URL))); got.err != nil || got.resp.StatusCode != 429 || len(b.sent()) != 1 {
			t.Fatalf("answer %v, %v, sent %d times", got.resp, got.err, len(b.sent()))
		}
		// A request ended while it waits out a pause before it was sent says so, and the server never saw it.
		c := answer(t, []int{429, 200}, http.Header{"Retry-After": {"45"}})
		p = newPauses()
		first := do(New(Config{Waits: p.Waits}), get(t, bg, c.server.URL))
		firstTimer := p.next(t)
		ctx, cancel = context.WithCancel(bg)
		second := do(New(Config{Waits: p.Waits}), get(t, ctx, c.server.URL))
		p.next(t)
		cancel()
		if got := wait.Recv(t, "the answer", second); !errors.Is(got.err, ErrNotSent) || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("answer %v, %v", got.resp, got.err)
		}
		p.runOut(firstTimer)
		wait.Recv(t, "the first answer", first)
		if len(c.sent()) != 2 {
			t.Errorf("sent %d times, want twice (the first request's)", len(c.sent()))
		}
		// An ended request with no pause is no server asking to wait.
		d := answer(t, []int{200})
		ctx, cancel = context.WithCancel(bg)
		cancel()
		if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), get(t, ctx, d.server.URL))); !errors.Is(got.err, context.Canceled) || errors.Is(got.err, ErrNotSent) {
			t.Fatalf("answer %v, %v", got.resp, got.err)
		}
	}) {
		return
	}

	if !t.Run("pauses are shared by server and apart by account", func(t *testing.T) {
		a := answer(t, []int{429, 200}, http.Header{"Retry-After": {"45"}})
		p := newPauses()
		first := do(New(Config{Waits: p.Waits}), get(t, bg, a.server.URL))
		firstTimer := p.next(t)
		second := do(New(Config{Waits: p.Waits}), get(t, bg, a.server.URL))
		secondTimer := p.next(t)
		if secondTimer.wait != 45*time.Second || len(a.sent()) != 1 {
			t.Errorf("the other client waits %v, %d sent during the pause", secondTimer.wait, len(a.sent()))
		}
		p.runOut(firstTimer)
		secondTimer.does()
		for _, result := range []<-chan done{first, second} {
			if got := wait.Recv(t, "an answer", result); got.err != nil || got.resp.StatusCode != 200 {
				t.Fatalf("answer %v, %v", got.resp, got.err)
			}
		}
		// Accounts on one host are paused apart.
		b := answer(t, []int{429, 200, 200}, http.Header{"Retry-After": {"45"}})
		p = newPauses()
		c := New(Config{Waits: p.Waits})
		withAuth := func(token string) *http.Request {
			req := get(t, bg, b.server.URL)
			req.Header.Set("Authorization", "Bearer "+token)
			return req
		}
		one := do(c, withAuth("one"))
		oneTimer := p.next(t)
		if got := wait.Recv(t, "the other account's answer", do(c, withAuth("two"))); got.err != nil || got.resp.StatusCode != 200 {
			t.Fatalf("the other account's answer %v, %v", got.resp, got.err)
		}
		p.runOut(oneTimer)
		wait.Recv(t, "the first account's answer", one)
	}) {
		return
	}

	if !t.Run("a request is observed by its method", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "missing") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var got []wiretime.Request
		wiretime.SetObserver(func(r wiretime.Request) {
			if r.Server == u.Host {
				mu.Lock()
				got = append(got, r)
				mu.Unlock()
			}
		})
		t.Cleanup(func() { wiretime.SetObserver(nil) })
		c := New(Config{})
		for _, path := range []string{"/dav/cal/bo%40example.org/default/", "/dav/missing"} {
			req, err := http.NewRequest("PROPFIND", srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("observed %+v", got)
		}
		for _, r := range got {
			if r.Protocol != "http" || r.Op != "PROPFIND" || r.Took <= 0 || strings.Contains(fmt.Sprintf("%+v", r), "example.org") {
				t.Fatalf("observed %+v", r)
			}
		}
		if got[0].Failed || !got[1].Failed {
			t.Fatalf("a 207 is no failure and a 404 is: %+v", got)
		}
	}) {
		return
	}

	t.Run("a wait is run out by hand", func(t *testing.T) {
		// A server that never answers holds a request until the client's wait is run out, as its
		// Total passing would: that ends the request in flight and every one after it as a timeout.
		release := make(chan struct{})
		quiet := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		t.Cleanup(quiet.Close)
		t.Cleanup(func() { close(release) })
		runOut := make(chan struct{})
		c := New(Config{RunOut: runOut, Waits: newPauses().Waits})
		inFlight := do(c, get(t, bg, quiet.URL))
		close(runOut)
		got := wait.Recv(t, "the request ends", inFlight)
		var timeout interface{ Timeout() bool }
		if !errors.As(got.err, &timeout) || !timeout.Timeout() || !errors.Is(got.err, context.DeadlineExceeded) && !errors.Is(got.err, os.ErrDeadlineExceeded) {
			t.Fatalf("in flight: %v", got.err)
		}
		if got := wait.Recv(t, "a later request ends", do(c, get(t, bg, quiet.URL))); !errors.As(got.err, &timeout) || !timeout.Timeout() {
			t.Fatalf("after: %v", got.err)
		}
		// A client with none is not held to it.
		a := answer(t, []int{200})
		if got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), get(t, bg, a.server.URL))); got.err != nil {
			t.Fatalf("no run-out: %v", got.err)
		}
	})
}
