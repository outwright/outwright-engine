// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"context"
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
	if auth := req.Header.Get("Authorization"); auth != "" {
		for id, secret := range r.devices {
			if auth == "Bearer "+secret {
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
	case req.Method == "GET" && path == "challenge":
		reply(200, map[string]string{"challenge": "c" + r.id()})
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
	ch, err := c.Challenge(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.RegisterDevice(context.Background(), "key", []byte{1, 2}, ch, []byte{0xab, 0xcd}, Development)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func subscribe(c *Client, d Device) (Subscription, error) {
	ch, err := c.Challenge(context.Background())
	if err != nil {
		return Subscription{}, err
	}
	return c.Subscribe(context.Background(), ch, []byte{9}, d)
}

func TestDeviceCallSendsTheBearerAndRejectsOddPaths(t *testing.T) {
	r, c := startRelay(t)
	d := register(t, c)
	sub, err := subscribe(c, d)
	if err != nil {
		t.Fatal(err)
	}
	r.push([]byte{7}, sub.ID)
	status, body, err := c.DeviceCall(context.Background(), d, "GET", "subscriptions/"+sub.ID+"/pending", nil)
	if err != nil || status != 200 || !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString([]byte{7}))) {
		t.Fatalf("%d %s %v", status, body, err)
	}
	stranger := Device{ID: d.ID, Secret: "wrong"}
	if status, _, _ := c.DeviceCall(context.Background(), stranger, "GET", "subscriptions/"+sub.ID+"/pending", nil); status != 401 {
		t.Fatalf("a stranger got %d", status)
	}
	before := r.requests.Load()
	for _, path := range []string{"subscriptions/../devices", "subscriptions/x?y=1", "subscriptions/%2e%2e", "", "a//b", "/a"} {
		if _, _, err := c.DeviceCall(context.Background(), d, "GET", path, nil); !errors.Is(err, ErrMalformed) {
			t.Errorf("%q: %v", path, err)
		}
	}
	if r.requests.Load() != before {
		t.Fatal("an odd path was sent")
	}
}

func TestRegistersAndSubscribes(t *testing.T) {
	r, c := startRelay(t)
	sub, err := subscribe(c, register(t, c))
	if err != nil || !strings.HasPrefix(sub.PushURL.String(), r.srv.URL) {
		t.Fatalf("%+v %v", sub, err)
	}
}

func TestEleventhSubscriptionIsLimit(t *testing.T) {
	_, c := startRelay(t)
	d := register(t, c)
	for range 10 {
		if _, err := subscribe(c, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := subscribe(c, d); !errors.Is(err, ErrLimit) {
		t.Fatalf("got %v", err)
	}
}

func TestPendingBodyIsNilUntilPushedAndActivateClearsIt(t *testing.T) {
	r, c := startRelay(t)
	d := register(t, c)
	sub, _ := subscribe(c, d)
	if b, err := c.PendingBody(context.Background(), sub, d); err != nil || b != nil {
		t.Fatalf("%v %v", b, err)
	}
	r.push([]byte{1, 2, 3}, sub.ID)
	if b, err := c.PendingBody(context.Background(), sub, d); err != nil || !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Fatalf("%v %v", b, err)
	}
	if err := c.Activate(context.Background(), sub, d); err != nil {
		t.Fatal(err)
	}
	if b, _ := c.PendingBody(context.Background(), sub, d); b != nil {
		t.Fatal("still held")
	}
}

func TestStatusesMapToErrors(t *testing.T) {
	r, c := startRelay(t)
	for _, tc := range []struct {
		status int
		want   error
	}{{429, ErrRateLimited}, {403, ErrAttest}, {409, ErrLimit}} {
		r.forced = &forcedAnswer{tc.status, `{"error":"x"}`}
		if _, err := c.Challenge(context.Background()); !errors.Is(err, tc.want) {
			t.Errorf("%d: %v", tc.status, err)
		}
	}
	r.forced = &forcedAnswer{401, `{}`}
	var h *HTTPError
	if _, err := c.Challenge(context.Background()); !errors.As(err, &h) || h.Status != 401 {
		t.Fatalf("401: %v", err)
	}
}

func TestOversizedAndGarbageAnswersAreMalformed(t *testing.T) {
	r, c := startRelay(t)
	r.forced = &forcedAnswer{200, `{"challenge":"` + strings.Repeat("a", 70_000) + `"}`}
	if _, err := c.Challenge(context.Background()); !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversized: %v", err)
	}
	r.forced = &forcedAnswer{200, "not json at all"}
	if _, err := c.Challenge(context.Background()); !errors.Is(err, ErrMalformed) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestPlainHTTPToARemoteHostIsRefused(t *testing.T) {
	base, _ := url.Parse("http://relay.example.org/v1")
	if _, err := (&Client{Base: base}).Challenge(context.Background()); !errors.Is(err, ErrTransport) {
		t.Fatalf("got %v", err)
	}
}

// relayBodySeeds are FuzzRelayBody's seeds, run as unit cases by TestRelayBodySeeds.
func relayBodySeeds(_ testing.TB, add func(body []byte)) {
	add([]byte(`{"challenge":"x"}`))
	add([]byte(`{"subscriptionId":"a","pushURL":"https://r.example.org/p"}`))
}

func TestRelayBodySeeds(t *testing.T) {
	relayBodySeeds(t, func(body []byte) { checkRelayBody(t, body) })
}

func checkRelayBody(t *testing.T, body []byte) {
	var a challengeAnswer
	_ = decode(body, &a)
	var s subscribeAnswer
	if decode(body, &s) == nil {
		_, _ = pushURL(s.PushURL)
	}
}
