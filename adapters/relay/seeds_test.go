// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

// relayAnswersRig sets up what FuzzRelayAnswers reads against, hands its seeds to add and gives
// back its check; TestRelayAnswersSeeds runs the seeds as unit cases.
func relayAnswersRig(f testing.TB, add func(s int, b []byte)) func(*testing.T, int, []byte) {
	var mu sync.Mutex
	var status int
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		s, b := status, body
		mu.Unlock()
		w.WriteHeader(s)
		_, _ = w.Write(b)
	}))
	f.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL + "/v1")
	c := &Client{Base: base, HTTP: srv.Client()}
	add(201, []byte(`{"deviceId":"d","deviceSecret":"s"}`))
	add(201, []byte(`{"subscriptionId":"a","pushURL":"https://r.example.org/p"}`))
	add(201, []byte(`{"subscriptionId":"a","pushURL":"javascript:alert(1)"}`))
	add(200, []byte(`{"body":"aGVsbG8="}`))
	add(200, []byte(`{"body":"not base64"}`))
	add(200, []byte(`{"challenge":"x"}`))
	add(429, []byte(`{"error":"slow down"}`))
	return func(t *testing.T, s int, b []byte) {
		if s < 200 || s > 599 {
			s = 200
		}
		mu.Lock()
		status, body = s, b
		mu.Unlock()
		ctx := context.Background()
		d := Device{ID: "d1", Secret: "s1"}
		_, _ = c.Challenge(ctx)
		_, _ = c.RegisterDevice(ctx, "key", []byte{1}, "c", []byte{2}, Development)
		if sub, err := c.Subscribe(ctx, "c", []byte{3}, d); err == nil {
			if sub.PushURL == nil || !(sub.PushURL.Scheme == "https" || isLoopback(sub.PushURL)) {
				t.Fatalf("pushes to %v", sub.PushURL)
			}
		}
		_, _ = c.PendingBody(ctx, Subscription{ID: "s1"}, d)
	}
}

func TestRelayAnswersSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, int, []byte)
	check = relayAnswersRig(t, func(s int, b []byte) { cases = append(cases, func() { check(t, s, b) }) })
	for _, c := range cases {
		c()
	}
}
