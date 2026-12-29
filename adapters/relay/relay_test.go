// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestRelayClient is the push relay's client against a fake relay on loopback: how a device calls
// it, what it answers and how each answer is told, and the Web Push keys and bodies.
func TestRelayClient(t *testing.T) {
	ctx := context.Background()
	r, c := startRelay(t)
	d := register(t, c)
	// ask is a call that carries no device secret, for how an answer is told.
	ask := func(cl *Client) error {
		_, err := cl.RegisterDevice(ctx, []byte{1}, Development)
		return err
	}

	if !t.Run("a device call sends its bearer, and odd paths are refused unsent", func(t *testing.T) {
		sub, err := subscribe(c, d)
		if err != nil || !strings.HasPrefix(sub.PushURL.String(), r.srv.URL) {
			t.Fatalf("%+v %v", sub, err)
		}
		r.push([]byte{7}, sub.ID)
		status, body, err := c.DeviceCall(ctx, d, "GET", "subscriptions/"+sub.ID+"/pending", nil)
		if err != nil || status != 200 || !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString([]byte{7}))) {
			t.Fatalf("%d %s %v", status, body, err)
		}
		if status, _, _ := c.DeviceCall(ctx, Device{ID: d.ID, Secret: "wrong"}, "GET", "subscriptions/"+sub.ID+"/pending", nil); status != 401 {
			t.Fatalf("a stranger got %d", status)
		}
		before := r.requests.Load()
		for _, path := range []string{"subscriptions/../devices", "subscriptions/x?y=1", "subscriptions/%2e%2e", "", "a//b", "/a"} {
			// Nothing was sent, so no answer of the relay's was malformed.
			if _, _, err := c.DeviceCall(ctx, d, "GET", path, nil); !errors.Is(err, ErrNotSent) || errors.Is(err, ErrMalformed) {
				t.Errorf("%q: %v", path, err)
			}
		}
		if r.requests.Load() != before {
			t.Fatal("an odd path was sent")
		}
		// A secret holding CR, LF or NUL never makes a header of its own.
		var mu sync.Mutex
		var got []http.Header
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			got = append(got, req.Header.Clone())
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		}))
		t.Cleanup(srv.Close)
		base, _ := url.Parse(srv.URL + "/v1")
		if _, _, err := (&Client{Base: base, HTTP: srv.Client()}).DeviceCall(ctx, Device{ID: "d1", Secret: "s1\r\nX-Evil: 1\x00"}, "GET", "x", nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || got[0].Get("X-Evil") != "" || got[0].Get("X-Device-Secret") != "s1X-Evil: 1" || got[0].Values("Authorization") != nil {
			t.Errorf("headers %v", got)
		}
		// A 401 of the app's proof is no word on the device, whose own is.
		for challenge, want := range map[string]error{`DPoP error="invalid_token"`: ErrRefused, `dpop`: ErrRefused, "": nil} {
			refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if challenge != "" {
					w.Header().Set("WWW-Authenticate", challenge)
				}
				w.WriteHeader(401)
			}))
			at, _ := url.Parse(refusing.URL)
			status, _, err := (&Client{Base: at, HTTP: refusing.Client()}).DeviceCall(ctx, Device{ID: "d1", Secret: "s1"}, "GET", "x", nil)
			refusing.Close()
			if !errors.Is(err, want) || want == nil && status != 401 {
				t.Errorf("challenge %q: %d %v", challenge, status, err)
			}
		}
	}) {
		return
	}

	if !t.Run("the eleventh subscription is the limit, a pending body is nil until pushed, and activate clears it", func(t *testing.T) {
		// One device holds ten subscriptions.
		own := register(t, c)
		var last Subscription
		for range 10 {
			var err error
			if last, err = subscribe(c, own); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := subscribe(c, own); !errors.Is(err, ErrLimit) {
			t.Fatalf("the eleventh: %v", err)
		}
		if b, err := c.PendingBody(ctx, last, own); err != nil || b != nil {
			t.Fatalf("%v %v", b, err)
		}
		r.push([]byte{1, 2, 3}, last.ID)
		if b, err := c.PendingBody(ctx, last, own); err != nil || !bytes.Equal(b, []byte{1, 2, 3}) {
			t.Fatalf("%v %v", b, err)
		}
		if err := c.Activate(ctx, last, own); err != nil {
			t.Fatal(err)
		}
		if b, _ := c.PendingBody(ctx, last, own); b != nil {
			t.Fatal("still held")
		}
		if err := c.Unsubscribe(ctx, last, own); err != nil {
			t.Fatal(err)
		}
		if _, err := subscribe(c, own); err != nil {
			t.Fatalf("room again after an unsubscribe: %v", err)
		}
	}) {
		return
	}

	if !t.Run("statuses map to errors, and answers that are too long or not JSON are malformed", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			want   error
		}{{429, ErrRateLimited}, {403, ErrRefused}, {409, ErrLimit}} {
			r.forced = &forcedAnswer{tc.status, `{"error":"x"}`}
			if err := ask(c); !errors.Is(err, tc.want) {
				t.Errorf("%d: %v", tc.status, err)
			}
		}
		r.forced = &forcedAnswer{401, `{}`}
		var h *HTTPError
		if err := ask(c); !errors.As(err, &h) || h.Status != 401 {
			t.Fatalf("401: %v", err)
		}
		small := *c
		small.MaxAnswer = 2 << 10
		answer := func(n int) *forcedAnswer {
			return &forcedAnswer{201, `{"deviceId":"d","deviceSecret":"` + strings.Repeat("a", n) + `"}`}
		}
		r.forced = answer(3 << 10)
		if err := ask(&small); !errors.Is(err, ErrMalformed) {
			t.Fatalf("oversized: %v", err)
		}
		r.forced = answer(1 << 10)
		if err := ask(&small); err != nil {
			t.Fatalf("within the cap: %v", err)
		}
		r.forced = &forcedAnswer{201, "not json at all"}
		if err := ask(c); !errors.Is(err, ErrMalformed) {
			t.Fatalf("garbage: %v", err)
		}
		r.forced = nil
		relayBodySeeds(t, func(body []byte) { checkRelayBody(t, body) })
		runAnswerSeeds(t)
	}) {
		return
	}

	if !t.Run("what is unsafe is refused: plain HTTP off this computer, a redirect, a failed network", func(t *testing.T) {
		remote, _ := url.Parse("http://relay.example.org/v1")
		if err := ask(&Client{Base: remote}); !errors.Is(err, ErrTransport) {
			t.Fatalf("plain HTTP to a remote host: %v", err)
		}
		for text, want := range map[string]bool{
			"http://localhost./v1/push/a": true, "http://127.0.0.1./v1/push/a": false, "http://127.0.0.2/v1/push/a": true,
			"http://example.org/v1/push/a": false, "https://example.org/v1/push/a": true,
		} {
			if _, err := pushURL(text); (err == nil) != want {
				t.Errorf("push URL %s: %v, want ok %v", text, err, want)
			}
		}
		// A redirect is never followed with the secret, whichever client is asked with.
		var reached atomic.Int32
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1) }))
		t.Cleanup(elsewhere.Close)
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, elsewhere.URL+"/took", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(redirecting.Close)
		base, _ := url.Parse(redirecting.URL + "/v1")
		device := Device{ID: "d1", Secret: "the-device-secret"}
		for name, h := range map[string]*http.Client{"given": {}, "default": nil} {
			cl := &Client{Base: base, HTTP: h}
			if status, _, err := cl.DeviceCall(ctx, device, "GET", "subscriptions/s1/pending", nil); err == nil && status == 200 {
				t.Errorf("%s client: the redirect was followed (%d)", name, status)
			}
			if err := cl.Unsubscribe(ctx, Subscription{ID: "s1"}, device); err == nil {
				t.Errorf("%s client: a redirect answered as done", name)
			}
		}
		if n := reached.Load(); n != 0 {
			t.Fatalf("the redirect's target was asked %d times", n)
		}
		// A relay that cannot be reached is ErrTransport with the network's cause.
		gone := httptest.NewServer(http.NotFoundHandler())
		goneBase, _ := url.Parse(gone.URL + "/v1")
		gone.Close()
		err := ask(&Client{Base: goneBase, HTTP: gone.Client()})
		var cause *net.OpError
		if !errors.Is(err, ErrTransport) || !errors.As(err, &cause) {
			t.Fatalf("got %v", err)
		}
	}) {
		return
	}

	t.Run("Web Push keys and bodies", func(t *testing.T) {
		k := vectorKeys(t, nil)
		if k.P256DH() != vectorPublic || k.AuthString() != vectorAuth {
			t.Fatalf("keys %s %s", k.P256DH(), k.AuthString())
		}
		if plain, err := k.Decrypt(b64(t, vectorBody)); err != nil || string(plain) != vectorPlain {
			t.Fatalf("the RFC 8291 Appendix A vector: %q %v", plain, err)
		}
		fresh, err := GenerateKeys()
		if err != nil {
			t.Fatal(err)
		}
		again, err := KeysFromRaw(fresh.Raw())
		if err != nil || again.P256DH() != fresh.P256DH() || again.AuthString() != fresh.AuthString() || len(b64(t, fresh.P256DH())) != 65 || len(b64(t, fresh.AuthString())) != 16 {
			t.Fatalf("round trip: %v", err)
		}
		if other, _ := GenerateKeys(); other.P256DH() == fresh.P256DH() {
			t.Fatal("the same key twice")
		}
		if _, err := vectorKeys(t, bytes.Repeat([]byte{7}, 16)).Decrypt(b64(t, vectorBody)); !errors.Is(err, ErrCrypto) {
			t.Fatalf("a wrong auth: %v", err)
		}
		if _, err := k.Decrypt(append(b64(t, vectorBody), make([]byte, MaxBody)...)); err == nil {
			t.Fatal("an oversized body decrypted")
		}
		runDecryptSeeds(t)
	})
}
