// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/fakes/pauses"
)

// fakeRelay is the relay's API in memory: devices, up to ten subscriptions a device, held bodies.
type fakeRelay struct {
	srv      *httptest.Server
	mu       sync.Mutex
	devices  map[string]string // id → secret
	subs     map[string]string // id → device
	held     map[string][]byte
	forced   *forcedAnswer
	requests atomic.Int32
	next     int
}

type forcedAnswer struct {
	status int
	body   string
}

func startRelay(t *testing.T) (*fakeRelay, *Client) {
	t.Helper()
	r := &fakeRelay{devices: map[string]string{}, subs: map[string]string{}, held: map[string][]byte{}}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	base, _ := url.Parse(r.srv.URL + "/v1")
	return r, &Client{Base: base, HTTP: r.srv.Client()}
}

func (r *fakeRelay) id() string {
	r.next++
	return fmt.Sprintf("id%d", r.next)
}

func (r *fakeRelay) push(body []byte, sub string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held[sub] = body
}

func (r *fakeRelay) serve(w http.ResponseWriter, req *http.Request) {
	r.requests.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if f := r.forced; f != nil {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	path := strings.TrimPrefix(req.URL.Path, "/v1/")
	parts := strings.Split(path, "/")
	device := ""
	if auth := req.Header.Get(SecretHeader); auth != "" {
		for id, secret := range r.devices {
			if auth == secret {
				device = id
			}
		}
		if device == "" {
			w.WriteHeader(401)
			return
		}
	}
	reply := func(status int, v any) {
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	switch {
	case req.Method == "POST" && path == "devices":
		id, secret := r.id(), "s"+r.id()
		r.devices[id] = secret
		reply(201, map[string]string{"deviceId": id, "deviceSecret": secret})
	case req.Method == "POST" && path == "subscriptions" && device != "":
		n := 0
		for _, d := range r.subs {
			if d == device {
				n++
			}
		}
		if n >= 10 {
			reply(409, map[string]string{"error": "limit"})
			return
		}
		id := r.id()
		r.subs[id] = device
		reply(201, map[string]string{"subscriptionId": id, "pushURL": r.srv.URL + "/v1/push/" + id})
	case req.Method == "GET" && len(parts) == 3 && parts[0] == "subscriptions" && parts[2] == "pending" && device != "":
		body, ok := r.held[parts[1]]
		if !ok {
			reply(204, nil)
			return
		}
		reply(200, map[string]string{"body": base64.StdEncoding.EncodeToString(body)})
	case req.Method == "POST" && len(parts) == 3 && parts[2] == "activate" && device != "":
		delete(r.held, parts[1])
		reply(204, nil)
	case req.Method == "DELETE" && len(parts) == 2 && parts[0] == "subscriptions" && device != "":
		delete(r.subs, parts[1])
		reply(204, nil)
	default:
		reply(404, nil)
	}
}

func register(t *testing.T, c *Client) Device {
	t.Helper()
	d, err := c.RegisterDevice(context.Background(), []byte{0xab, 0xcd}, Development)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func subscribe(c *Client, d Device) (Subscription, error) {
	return c.Subscribe(context.Background(), d)
}

// relayBodySeeds are FuzzRelayBody's seeds.
func relayBodySeeds(_ testing.TB, add func(body []byte)) {
	add([]byte(`{"deviceId":"d","deviceSecret":"s"}`))
	add([]byte(`{"subscriptionId":"a","pushURL":"https://r.example.org/p"}`))
}

func checkRelayBody(t *testing.T, body []byte) {
	var s subscribeAnswer
	if decode(body, &s) == nil {
		_, _ = pushURL(s.PushURL)
	}
}

// relayAnswersRig sets up what FuzzRelayAnswers reads against, hands its seeds to add and gives
// back its check.
func relayAnswersRig(f testing.TB, add func(s int, retryAfter string, b []byte)) func(*testing.T, int, string, []byte) {
	var mu sync.Mutex
	var status int
	var wait string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		s, ra, b := status, wait, body
		mu.Unlock()
		if ra != "" {
			w.Header().Set("Retry-After", ra)
		}
		w.WriteHeader(s)
		_, _ = w.Write(b)
	}))
	f.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL + "/v1")
	// The client the engine speaks to the relay with: a 429's Retry-After is waited out, on pauses
	// that take no real time.
	c := &Client{Base: base, HTTP: httpx.New(httpx.Config{Protocol: "relay", Waits: pauses.Skipped()})}
	add(201, "", []byte(`{"deviceId":"d","deviceSecret":"s"}`))
	add(201, "", []byte(`{"subscriptionId":"a","pushURL":"https://r.example.org/p"}`))
	add(201, "", []byte(`{"subscriptionId":"a","pushURL":"javascript:alert(1)"}`))
	add(200, "", []byte(`{"body":"aGVsbG8="}`))
	add(200, "", []byte(`{"body":"not base64"}`))
	add(403, "", []byte(`{"error":"attest"}`))
	add(429, "", []byte(`{"error":"slow down"}`))
	add(429, "7", []byte(`{"error":"slow down"}`))
	add(429, "Wed, 21 Oct 2015 07:28:00 GMT", nil)
	add(429, "-1", nil)
	add(429, "99999999999999999999", nil)
	add(503, "soon", []byte(`{}`))
	return func(t *testing.T, s int, retryAfter string, b []byte) {
		if s < 200 || s > 599 {
			s = 200
		}
		mu.Lock()
		status, wait, body = s, httpHeaderValue(retryAfter), b
		mu.Unlock()
		ctx := context.Background()
		d := Device{ID: "d1", Secret: "s1"}
		_, _ = c.RegisterDevice(ctx, []byte{2}, Development)
		if sub, err := c.Subscribe(ctx, d); err == nil {
			if sub.PushURL == nil || !(sub.PushURL.Scheme == "https" || isLoopback(sub.PushURL)) {
				t.Fatalf("pushes to %v", sub.PushURL)
			}
		}
		_, _ = c.PendingBody(ctx, Subscription{ID: "s1"}, d)
	}
}

// httpHeaderValue is v as a header may carry it: no control byte, at most a line's worth.
func httpHeaderValue(v string) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	return v[:min(len(v), 256)]
}

// RFC 8291 Section 5 and Appendix A, copied verbatim (whitespace removed).
const (
	vectorBody = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	vectorPrivate = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	vectorPublic  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	vectorAuth    = "BTBZMqHH6r4Tts7J_aSIgg"
	vectorPlain   = "When I grow up, I want to be a watermelon"
)

func b64(t testing.TB, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func vectorKeys(t testing.TB, auth []byte) Keys {
	t.Helper()
	if auth == nil {
		auth = b64(t, vectorAuth)
	}
	k, err := KeysFromRaw(append(b64(t, vectorPrivate), auth...))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// KeysFromRaw reads the layout Raw writes; anything else is ErrCrypto.
func KeysFromRaw(raw []byte) (Keys, error) {
	if len(raw) != privateKeyCount+authCount {
		return Keys{}, ErrCrypto
	}
	private, err := ecdh.P256().NewPrivateKey(raw[:privateKeyCount])
	if err != nil {
		return Keys{}, ErrCrypto
	}
	return Keys{private: private, auth: bytes.Clone(raw[privateKeyCount:])}, nil
}

// decryptRig sets up what FuzzDecrypt reads against, hands its seeds to add and gives back its
// check.
func decryptRig(f testing.TB, add func(body []byte)) func(*testing.T, []byte) {
	add(b64(f, vectorBody))
	add([]byte{})
	k := vectorKeys(f, nil)
	return func(t *testing.T, body []byte) {
		if _, err := k.Decrypt(body); err != nil && !errors.Is(err, ErrCrypto) && !errors.Is(err, ErrMalformed) {
			t.Fatalf("an error of neither kind: %v", err)
		}
	}
}

// runAnswerSeeds runs the seeds of FuzzRelayAnswers as unit cases.
func runAnswerSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, int, string, []byte)
	check = relayAnswersRig(t, func(s int, ra string, b []byte) { cases = append(cases, func() { check(t, s, ra, b) }) })
	for _, c := range cases {
		c()
	}
}

// runDecryptSeeds runs the seeds of FuzzDecrypt as unit cases.
func runDecryptSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = decryptRig(t, func(body []byte) { cases = append(cases, func() { check(t, body) }) })
	for _, c := range cases {
		c()
	}
}
