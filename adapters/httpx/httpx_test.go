// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// This computer is localhost, ::1 and all of 127.0.0.0/8, however it is written; a name that
// only starts like one is not, nor an address with a final dot (a name DNS is asked for).
func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LocalHost": true, "localhost.": true, "127.0.0.1": true, "127.1.2.3": true,
		"127.0.0.1.": false, "::1": true, "[::1]": true, "0:0:0:0:0:0:0:1": true,
		"": false, "example.org": false, "127.example.org": false, "128.0.0.1": false, "::2": false,
		"localhost.example.org": false, "10.0.0.1": false, "127.0.0.256": false, "127.0.0": false,
		"127.0.0.1.example.org": false,
	} {
		if got := IsLoopback(host); got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", host, got, want)
		}
	}
}

// A redirect comes back as the answer, whichever client is given.
func TestNoRedirectsReturnsTheRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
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
}

// A proxy named in the environment is not used.
func TestNewIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
	wrapped, ok := New(Config{Dial: time.Second}).Transport.(interface{ Unwrap() http.RoundTripper })
	if !ok {
		t.Fatal("the client does not wait out a server's ask to wait")
	}
	transport, ok := wrapped.Unwrap().(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("the client goes through a proxy")
	}
}

func TestReadCapped(t *testing.T) {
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
}

// isLoopbackSeeds are FuzzIsLoopback's seeds, run as unit cases by TestIsLoopbackSeeds.
func isLoopbackSeeds(_ testing.TB, add func(host string)) {
	for _, s := range []string{"localhost", "127.0.0.1", "[::1]", "example.org", "...", "["} {
		add(s)
	}
}

func TestIsLoopbackSeeds(t *testing.T) {
	isLoopbackSeeds(t, func(host string) { checkIsLoopback(t, host) })
}

func checkIsLoopback(t *testing.T, host string) {
	if IsLoopback(host) && strings.Contains(strings.ToLower(host), "example") {
		t.Fatalf("%q is no loopback", host)
	}
}

var retryNow = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func retryAfterSeeds(_ testing.TB, add func(value string)) {
	for _, s := range []string{"", "30", " 120 ", "-5", "99999999999999999999", "Sun, 13 Dec 2026 10:05:00 GMT",
		"Sat, 12 Dec 2026 10:00:00 GMT", "soon", strings.Repeat("1", MaxRetryAfterText+1)} {
		add(s)
	}
}

func TestRetryAfterSeeds(t *testing.T) {
	retryAfterSeeds(t, func(value string) { checkRetryAfter(t, value) })
}

// checkRetryAfter: whatever the value, the wait is within a year and never below zero, and no
// value is a wait without being given.
func checkRetryAfter(t *testing.T, value string) {
	wait, given := RetryAfter(value, retryNow)
	if wait < 0 || wait > longestRetryAfter || (!given && wait != 0) {
		t.Fatalf("%q: %v, %v", value, wait, given)
	}
}

// A Retry-After asks for its seconds or the time until its date; none is no wait, and what is
// neither, or a date gone by, is given with no wait.
func TestRetryAfterIsItsSecondsOrTheTimeUntilItsDate(t *testing.T) {
	for value, want := range map[string]struct {
		wait  time.Duration
		given bool
	}{
		"":                                       {0, false},
		"30":                                     {30 * time.Second, true},
		" 120 ":                                  {2 * time.Minute, true},
		"-5":                                     {0, true},
		"99999999999999999999":                   {0, true},
		"Sun, 13 Dec 2026 10:05:00 GMT":          {5 * time.Minute, true},
		"Sat, 12 Dec 2026 10:00:00 GMT":          {0, true},
		"soon":                                   {0, true},
		strings.Repeat("1", MaxRetryAfterText+1): {0, true},
	} {
		if wait, given := RetryAfter(value, retryNow); wait != want.wait || given != want.given {
			t.Errorf("%q: %v %v, want %v %v", value, wait, given, want.wait, want.given)
		}
	}
	if wait, _ := RetryAfter("9999999999", retryNow); wait != longestRetryAfter {
		t.Errorf("a wait of centuries is %v, want a year at most", wait)
	}
}
