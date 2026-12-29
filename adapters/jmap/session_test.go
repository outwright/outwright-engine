// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/model"
)

// step runs one step of a scenario and ends the scenario when it fails: the steps after it build
// on the state it leaves.
func step(t *testing.T, name string, body func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, body) {
		t.FailNow()
	}
}

// notSent is a transport that never sent the request: the server's pause ended it.
type notSent struct{ cause error }

func (n notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.Join(httpx.ErrNotSent, n.cause)
}

// Session discovery, the push subscription and the identities, against one small fake server.
func TestJMAPSession(t *testing.T) {
	f, host := startServer(t)
	open := func(auth Auth) error {
		_, _, err := Open(bg, nil, "http://"+host, auth)
		return err
	}
	owner := Auth{User: user, Password: model.NewSecret(password)}

	step(t, "the session is discovered, the identity is the server header, and the push subscription is created, verified, renewed and destroyed", func(t *testing.T) {
		c, identity, err := Discover(bg, nil, "http://"+host, user, model.NewSecret(password))
		if err != nil || identity != "Fake/1.0" {
			t.Fatalf("%q %v", identity, err)
		}
		id := create(t, c)
		s := f.subs[id]
		if s == nil || len(s.Types) != 1 || s.Types[0] != "EmailDelivery" || s.P256DH != p256dh || s.Auth != auth ||
			s.DeviceClientID != "device-1" || s.Expires != "2027-01-15T08:00:00Z" {
			t.Fatalf("subscription %+v", s)
		}
		if err := c.Verify(bg, id, "wrong"); !errors.Is(err, ErrRefused) {
			t.Errorf("a wrong code: %v", err)
		}
		if err := c.Verify(bg, id, f.subs[id].Code); err != nil || !f.subs[id].Verified {
			t.Errorf("%v %+v", err, f.subs[id])
		}
		if err := c.Renew(bg, id, time.Unix(1_900_000_000, 0)); err != nil || f.subs[id].Expires != "2030-03-17T17:46:40Z" {
			t.Errorf("%v %+v", err, f.subs[id])
		}
		other := create(t, c)
		delete(f.subs, other)
		if err := c.Renew(bg, other, time.Unix(1_900_000_000, 0)); !errors.Is(err, ErrNotFound) {
			t.Errorf("a lost subscription: %v", err)
		}
		if err := c.Destroy(bg, id); err != nil || len(f.subs) != 0 {
			t.Errorf("%v %d", err, len(f.subs))
		}
		if err := c.Destroy(bg, id); !errors.Is(err, ErrRefused) {
			t.Errorf("again: %v", err)
		}
		good := []byte(`{"@type":"PushVerification","pushSubscriptionId":"x","verificationCode":"c"}`)
		if VerificationCode(good, "x") != "c" || VerificationCode(good, "y") != "" || VerificationCode(make([]byte, maxVerification+1), "x") != "" {
			t.Error("the verification code is read for its subscription only, within its size")
		}
	})

	step(t, "the endpoint is https except loopback named plain, and a session is held to its host, credentials and size", func(t *testing.T) {
		e, err := endpointOf("mail.example.org")
		if err != nil || e.scheme != "https" {
			t.Fatalf("%+v %v", e, err)
		}
		for text, want := range map[string]bool{"http://mail.example.org/jmap/": false, "https://other.example.org/jmap/": false, "https://mail.example.org/jmap/": true} {
			u, _ := url.Parse(text)
			if e.owns(u) != want {
				t.Errorf("%s owned: %v", text, !want)
			}
		}
		if _, err := endpointOf("http://mail.example.org"); err == nil {
			t.Error("plain HTTP to a server elsewhere was taken")
		}
		for _, h := range []string{"127.0.0.1:8080", "localhost", "[::1]:99"} {
			if e, err := endpointOf(h); err != nil || e.scheme != "https" {
				t.Errorf("%s: %+v %v, want https", h, e, err)
			}
		}
		if e, err := endpointOf("http://127.0.0.1:8080"); err != nil || e.scheme != "http" {
			t.Errorf("plain HTTP named to loopback: %+v %v", e, err)
		}

		f.session = `{"apiUrl":"http://localhost:1/jmap/"}`
		if err := open(owner); !errors.Is(err, ErrMalformed) {
			t.Errorf("an API on another host: %v", err)
		}
		f.session = `{"apiUrl":"http://` + host + `/jmap/","accounts":{},"username":""}`
		if err := open(owner); !errors.Is(err, ErrAuth) {
			t.Errorf("anonymous: %v", err)
		}
		f.session = ""
		wrong := Auth{User: user, Password: model.NewSecret("hunter2-secret")}
		if err := open(wrong); !errors.Is(err, ErrAuth) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("a wrong password: %v", err)
		}
		f.session = `{"apiUrl":"http://` + host + `/jmap/","pad":"` + strings.Repeat("a", 6<<10) + `"}`
		small := owner
		small.MaxResponse = 4 << 10
		if err := open(small); !errors.Is(err, ErrMalformed) {
			t.Errorf("a session past the size cap: %v", err)
		}
		if err := open(owner); err != nil {
			t.Errorf("the same session under the default cap: %v", err)
		}
		f.session = ""
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
		c, _, err := Discover(bg, nil, "http://"+host, user, model.NewSecret(password))
		if err != nil {
			t.Fatal(err)
		}
		if transport, ok := httpx.Base(c.http).(*http.Transport); !ok {
			t.Errorf("transport %T", c.http.Transport)
		} else if transport.Proxy != nil {
			if via, err := transport.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "jmap.example.org"}}); err != nil || via != nil {
				t.Errorf("asked through %v (%v)", via, err)
			}
		}
	})

	step(t, "an HTTPS server on loopback is asked over HTTPS", func(t *testing.T) {
		var base string
		s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/.well-known/jmap" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"capabilities":{"urn:ietf:params:jmap:core":{},"urn:ietf:params:jmap:mail":{}},` +
				`"accounts":{"a1":{"name":"a","isPersonal":true,"accountCapabilities":{"urn:ietf:params:jmap:mail":{}}}},` +
				`"primaryAccounts":{"urn:ietf:params:jmap:mail":"a1"},"username":"a","state":"1",` +
				`"apiUrl":"` + base + `/jmap/","downloadUrl":"` + base + `/d/{accountId}/{blobId}/{name}?type={type}",` +
				`"uploadUrl":"` + base + `/u/{accountId}/","eventSourceUrl":"` + base + `/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
		}))
		t.Cleanup(s.Close)
		base = s.URL
		c, _, err := Open(bg, s.Client(), "https://"+strings.TrimPrefix(s.URL, "https://"), Auth{User: "a", Password: model.NewSecret("x")})
		if err != nil || c.Session().APIURL != base+"/jmap/" {
			t.Errorf("an HTTPS server on loopback: %v", err)
		}
	})

	step(t, "a request never sent is the server asking to wait, and one cancelled in a pause is cancelled", func(t *testing.T) {
		var h *HTTPError
		_, _, err := Open(bg, &http.Client{Transport: notSent{context.DeadlineExceeded}}, "https://jmap.example.org", owner)
		if !errors.As(err, &h) || h.Status != http.StatusTooManyRequests {
			t.Errorf("a request never sent: %v", err)
		}
		c := &Client{http: &http.Client{Transport: notSent{context.DeadlineExceeded}}, session: Session{EventSourceURL: "https://jmap.example.org/events"}}
		if err := c.Watch(bg, []string{"Email"}, time.Minute, func() {}, nil, func(map[string]string) {}); !errors.As(err, &h) || h.Status != http.StatusTooManyRequests {
			t.Errorf("an event source never opened: %v", err)
		}
		cancelled, cancel := context.WithCancel(bg)
		cancel()
		if _, _, err := Open(cancelled, &http.Client{Transport: notSent{context.Canceled}}, "https://jmap.example.org", owner); !errors.Is(err, ErrCancelled) {
			t.Errorf("a request cancelled in a pause: %v", err)
		}
		untrusted, reached := fakes.UntrustedHTTPS(t)
		for _, c := range []struct {
			name, host string
			want       error
		}{{"untrusted", "https://" + untrusted, ErrCertificate}, {"unknown host", fakes.UnknownHost, ErrUnknownHost}, {"refused port", "https://" + fakes.RefusedPort(t), ErrTransport}} {
			if _, _, err := Open(bg, httpx.New(httpx.Config{DialContext: fakes.Dial}), c.host, owner); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		if reached() != 0 {
			t.Error("the request went to a server not verified")
		}
	})

	step(t, "identities come from the primary submission account, none without submission, and another method's answer is refused", func(t *testing.T) {
		c := discover(t, host)
		if _, err := c.Identities(bg); !errors.Is(err, ErrNotFound) {
			t.Errorf("no submission: %v", err)
		}
		f.identities = []map[string]string{
			{"id": "i1", "email": "anna@example.org", "name": "Anna"},
			{"id": "i2", "email": "*@example.org", "name": ""},
			{"id": "i3", "email": "info@example.org", "name": "Info"},
		}
		got, err := discover(t, host).Identities(bg)
		want := []Identity{{Email: "anna@example.org", Name: "Anna"}, {Email: "*@example.org"}, {Email: "info@example.org", Name: "Info"}}
		if err != nil || !reflect.DeepEqual(got, want) || f.idAccount != "A1" {
			t.Errorf("got %+v for %q: %v", got, f.idAccount, err)
		}
		f.idAnswer = `{"methodResponses":[["error",{"type":"unknownMethod"},"0"]]}`
		if _, err := discover(t, host).Identities(bg); !errors.Is(err, ErrRefused) {
			t.Errorf("another method's answer: %v", err)
		}
	})
}
