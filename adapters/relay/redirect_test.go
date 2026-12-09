// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

// A relay that answers with a redirect is not followed: the device's secret goes nowhere but the
// relay, whichever client the relay is asked with.
func TestARedirectIsNeverFollowedWithTheSecret(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(200)
	}))
	t.Cleanup(elsewhere.Close)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/took", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(relay.Close)
	base, _ := url.Parse(relay.URL + "/v1")
	device := Device{ID: "d1", Secret: "the-device-secret"}
	for name, h := range map[string]*http.Client{"given": {}, "default": nil} {
		c := &Client{Base: base, HTTP: h}
		if status, _, err := c.DeviceCall(context.Background(), device, "GET", "subscriptions/s1/pending", nil); err == nil && status == 200 {
			t.Errorf("%s client: the redirect was followed (%d)", name, status)
		}
		if err := c.Unsubscribe(context.Background(), Subscription{ID: "s1"}, device); err == nil {
			t.Errorf("%s client: a redirect answered as done", name)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the redirect's target was asked %d times", n)
	}
}
