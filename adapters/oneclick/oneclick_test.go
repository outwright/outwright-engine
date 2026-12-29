// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oneclick

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// countingBody is an answer's body of size bytes that counts what is read of it.
type countingBody struct{ left, read int }

func (b *countingBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.left)
	b.left -= n
	b.read += n
	return n, nil
}

func (b *countingBody) Close() error { return nil }

type answering struct{ body *countingBody }

func (a answering) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: a.body, Header: http.Header{}}, nil
}

// TestOneClick is the one-click POST against an HTTPS server on loopback: what is sent, what is
// done with each answer, and what is refused before anything is sent.
func TestOneClick(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got struct{ method, body, contentType, cookie string }
	var elsewhere, reachedPrivate bool
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got.method, got.body, got.contentType, got.cookie = r.Method, string(b), r.Header.Get("Content-Type"), r.Header.Get("Cookie")
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) })
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { mu.Lock(); elsewhere = true; mu.Unlock() })
	mux.HandleFunc("/bad", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	if !t.Run("the form is posted once; a 2xx is done, a redirect is not followed, a 5xx is an error", func(t *testing.T) {
		if err := Post(ctx, srv.Client(), srv.URL+"/ok"); err != nil {
			t.Fatalf("ok: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if got.method != http.MethodPost || got.body != "List-Unsubscribe=One-Click" || got.contentType != "application/x-www-form-urlencoded" || got.cookie != "" {
			t.Fatalf("request %+v", got)
		}
		mu.Unlock()
		moved, bad := Post(ctx, srv.Client(), srv.URL+"/moved"), Post(ctx, srv.Client(), srv.URL+"/bad")
		mu.Lock()
		if moved == nil || elsewhere || bad == nil {
			t.Fatalf("302: %v (followed %v), 502: %v", moved, elsewhere, bad)
		}
		// A failure says what happened and never the list's address, which is the sender's text.
		if err := Post(ctx, srv.Client(), srv.URL+"/secret-bad"); err == nil || strings.Contains(err.Error(), "secret") || !errors.Is(err, ErrFailed) {
			t.Fatalf("answered: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a long answer is read only to its cap", func(t *testing.T) {
		body := &countingBody{left: 2 << 10}
		if err := post(ctx, &http.Client{Transport: answering{body}}, "https://lists.example.org/u", 1<<10); err != nil {
			t.Fatal(err)
		}
		if body.read > 1<<10 {
			t.Fatalf("read %d bytes of a cap of 1 KiB", body.read)
		}
	}) {
		return
	}

	if !t.Run("what is no https address is refused without a request", func(t *testing.T) {
		for _, target := range []string{"http://lists.example.org/u", "ftp://lists.example.org/u", "https://user:pw@lists.example.org/u", "::"} {
			body := &countingBody{}
			if err := Post(ctx, &http.Client{Transport: answering{body}}, target); err == nil {
				t.Errorf("%s taken", target)
			}
		}
	}) {
		return
	}

	t.Run("this computer and private networks are refused before connecting", func(t *testing.T) {
		private := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { mu.Lock(); reachedPrivate = true; mu.Unlock() }))
		t.Cleanup(private.Close)
		port := private.URL[strings.LastIndex(private.URL, ":"):]
		for _, target := range []string{"https://localhost" + port + "/", "https://127.0.0.1" + port + "/", "https://[::1]" + port + "/",
			"https://10.0.0.1/", "https://192.168.1.1/", "https://169.254.169.254/", "https://0.0.0.0" + port + "/"} {
			if err := Post(ctx, Client(), target); !errors.Is(err, ErrRefusedHost) {
				t.Errorf("%s: %v", target, err)
			}
		}
		mu.Lock()
		reached := reachedPrivate
		mu.Unlock()
		if reached {
			t.Fatal("a refused host was reached")
		}
		// Shared and benchmark ranges and a private address behind NAT64 are refused too; a public
		// address, behind NAT64 as well, is not.
		for _, c := range []struct {
			address string
			refused bool
		}{
			{"100.64.0.1:443", true}, {"100.127.255.254:443", true}, {"0.1.2.3:443", true}, {"198.18.0.1:443", true},
			{"[64:ff9b::a00:1]:443", true}, {"[64:ff9b::7f00:1]:443", true}, {"[fc00::1]:443", true},
			{"93.184.216.34:443", false}, {"[64:ff9b::5db8:d822]:443", false}, {"[2606:4700::1]:443", false},
		} {
			if err := refusePrivate("tcp", c.address, nil); (err != nil) != c.refused {
				t.Errorf("%s: %v", c.address, err)
			}
		}
	})
}
