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
	transport, ok := New(Config{Dial: time.Second}).Transport.(*http.Transport)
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
