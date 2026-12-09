// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

const (
	user     = "owner@example.org"
	password = "synthetic"
	p256dh   = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	auth     = "BTBZMqHH6r4Tts7J_aSIgg"
)

type fakeSub struct {
	DeviceClientID, URL, P256DH, Auth, Expires, Code string
	Types                                            []string
	Verified                                         bool
}

// fakeServer is a JMAP server's session (behind a redirect) and its PushSubscription/set.
type fakeServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	subs    map[string]*fakeSub
	session string // forced session body, "" for the real one
	next    int
	// identities, when not nil, are the submission account's Identity/get list, the session
	// naming that account; idAnswer, when set, is Identity/get's answer as it is.
	identities []map[string]string
	idAnswer   string
	idAccount  string // the accountId Identity/get was asked for
}

func startServer(t *testing.T) (*fakeServer, string) {
	t.Helper()
	f := &fakeServer{subs: map[string]*fakeSub{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	u, _ := url.Parse(f.srv.URL)
	return f, u.Host
}

func (f *fakeServer) authorised(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authorised(r) {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/.well-known/jmap":
		http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
	case "/jmap/session":
		w.Header().Set("Server", "Fake/1.0")
		if f.session != "" {
			_, _ = w.Write([]byte(f.session))
			return
		}
		session := map[string]any{"apiUrl": f.srv.URL + "/jmap/", "username": user}
		if f.identities != nil {
			session["primaryAccounts"] = map[string]string{"urn:ietf:params:jmap:mail": "A1", "urn:ietf:params:jmap:submission": "A1"}
		}
		_ = json.NewEncoder(w).Encode(session)
	case "/jmap/":
		var env struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		_ = json.NewDecoder(r.Body).Decode(&env)
		var method string
		_ = json.Unmarshal(env.MethodCalls[0][0], &method)
		var args map[string]json.RawMessage
		_ = json.Unmarshal(env.MethodCalls[0][1], &args)
		if method == "Identity/get" {
			_ = json.Unmarshal(args["accountId"], &f.idAccount)
			if f.idAnswer != "" {
				_, _ = w.Write([]byte(f.idAnswer))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"accountId": "A1", "list": f.identities}, "0"}}})
			return
		}
		result := map[string]any{}
		if raw, ok := args["create"]; ok {
			var create map[string]struct {
				DeviceClientID string            `json:"deviceClientId"`
				URL            string            `json:"url"`
				Keys           map[string]string `json:"keys"`
				Expires        string            `json:"expires"`
				Types          []string          `json:"types"`
			}
			_ = json.Unmarshal(raw, &create)
			created := map[string]any{}
			for k, c := range create {
				f.next++
				id := "ps" + string(rune('0'+f.next))
				f.subs[id] = &fakeSub{DeviceClientID: c.DeviceClientID, URL: c.URL, P256DH: c.Keys["p256dh"], Auth: c.Keys["auth"],
					Expires: c.Expires, Types: c.Types, Code: "code-" + id}
				created[k] = map[string]string{"id": id}
			}
			result["created"] = created
		}
		if raw, ok := args["update"]; ok {
			var update map[string]map[string]string
			_ = json.Unmarshal(raw, &update)
			updated, not := map[string]any{}, map[string]any{}
			for id, patch := range update {
				s, found := f.subs[id]
				switch {
				case !found:
					not[id] = map[string]string{"type": "notFound"}
				case patch["verificationCode"] != "" && patch["verificationCode"] != s.Code:
					not[id] = map[string]string{"type": "invalidProperties"}
				default:
					if patch["verificationCode"] != "" {
						s.Verified = true
					}
					if patch["expires"] != "" {
						s.Expires = patch["expires"]
					}
					updated[id] = nil
				}
			}
			result["updated"], result["notUpdated"] = updated, not
		}
		if raw, ok := args["destroy"]; ok {
			var ids []string
			_ = json.Unmarshal(raw, &ids)
			gone, not := []string{}, map[string]any{}
			for _, id := range ids {
				if _, found := f.subs[id]; found {
					delete(f.subs, id)
					gone = append(gone, id)
				} else {
					not[id] = map[string]string{"type": "notFound"}
				}
			}
			result["destroyed"], result["notDestroyed"] = gone, not
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"PushSubscription/set", result, "0"}}})
	default:
		w.WriteHeader(404)
	}
}

func discover(t *testing.T, host string) *Client {
	t.Helper()
	c, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var expires = time.Unix(1_800_000_000, 0)

func create(t *testing.T, c *Client) string {
	t.Helper()
	id, err := c.CreatePushSubscription(context.Background(), "device-1", "http://127.0.0.1:1/v1/push/abc", p256dh, auth, expires)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDiscoversSessionAndCreatesEmailDelivery(t *testing.T) {
	f, host := startServer(t)
	id := create(t, discover(t, host))
	s := f.subs[id]
	if s == nil || len(s.Types) != 1 || s.Types[0] != "EmailDelivery" || s.P256DH != p256dh || s.Auth != auth ||
		s.DeviceClientID != "device-1" || s.Expires != "2027-01-15T08:00:00Z" {
		t.Fatalf("subscription %+v", s)
	}
}

func TestIdentityIsTheServerHeader(t *testing.T) {
	_, host := startServer(t)
	_, identity, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password))
	if err != nil || identity != "Fake/1.0" {
		t.Fatalf("%q %v", identity, err)
	}
}

func TestVerifySendsTheCode(t *testing.T) {
	f, host := startServer(t)
	c := discover(t, host)
	id := create(t, c)
	if err := c.Verify(context.Background(), id, "wrong"); !errors.Is(err, ErrRefused) {
		t.Fatalf("a wrong code: %v", err)
	}
	if err := c.Verify(context.Background(), id, f.subs[id].Code); err != nil || !f.subs[id].Verified {
		t.Fatalf("%v %+v", err, f.subs[id])
	}
}

func TestRenewMovesTheExpiryAndALostOneIsNotFound(t *testing.T) {
	f, host := startServer(t)
	c := discover(t, host)
	id := create(t, c)
	if err := c.Renew(context.Background(), id, time.Unix(1_900_000_000, 0)); err != nil || f.subs[id].Expires != "2030-03-17T17:46:40Z" {
		t.Fatalf("%v %+v", err, f.subs[id])
	}
	delete(f.subs, id)
	if err := c.Renew(context.Background(), id, time.Unix(1_900_000_000, 0)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestDestroyRemoves(t *testing.T) {
	f, host := startServer(t)
	c := discover(t, host)
	id := create(t, c)
	if err := c.Destroy(context.Background(), id); err != nil || len(f.subs) != 0 {
		t.Fatalf("%v %d", err, len(f.subs))
	}
	if err := c.Destroy(context.Background(), id); !errors.Is(err, ErrRefused) {
		t.Fatalf("again: %v", err)
	}
}

func TestEndpointRefusesPlainHTTPToARemoteHost(t *testing.T) {
	e, err := endpointOf("mail.example.org")
	if err != nil || e.scheme != "https" {
		t.Fatalf("%+v %v", e, err)
	}
	for text, want := range map[string]bool{"http://mail.example.org/jmap/": false, "https://other.example.org/jmap/": false,
		"https://mail.example.org/jmap/": true} {
		u, _ := url.Parse(text)
		if e.owns(u) != want {
			t.Errorf("%s: %v", text, !want)
		}
	}
	if e, _ := endpointOf("http://127.0.0.1:9"); e.scheme != "http" {
		t.Fatal("loopback named plain is not plain")
	}
}

func TestAnAPIOnAnotherHostIsMalformed(t *testing.T) {
	f, host := startServer(t)
	f.session = `{"apiUrl":"http://localhost:1/jmap/"}`
	if _, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v", err)
	}
}

func TestWrongPasswordAndAnonymousSessionAreAuth(t *testing.T) {
	f, host := startServer(t)
	if _, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret("nope")); !errors.Is(err, ErrAuth) {
		t.Fatalf("wrong password: %v", err)
	}
	f.session = `{"apiUrl":"http://` + host + `/jmap/","accounts":{},"username":""}`
	if _, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password)); !errors.Is(err, ErrAuth) {
		t.Fatalf("anonymous: %v", err)
	}
}

func TestASessionOver1MiBIsMalformed(t *testing.T) {
	f, host := startServer(t)
	f.session = `{"apiUrl":"http://` + host + `/jmap/","pad":"` + strings.Repeat("a", 1<<20) + `"}`
	if _, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v", err)
	}
}

func TestErrorsNeverCarryThePassword(t *testing.T) {
	_, host := startServer(t)
	_, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret("hunter2-secret"))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("got %v", err)
	}
}

func TestVerificationCodeIsReadForItsSubscriptionOnly(t *testing.T) {
	good := []byte(`{"@type":"PushVerification","pushSubscriptionId":"x","verificationCode":"c"}`)
	if VerificationCode(good, "x") != "c" || VerificationCode(good, "y") != "" {
		t.Fatal("the code")
	}
	if VerificationCode(make([]byte, 20_000), "x") != "" {
		t.Fatal("a huge body")
	}
}

// verificationCodeSeeds are FuzzVerificationCode's seeds, run as unit cases by
// TestVerificationCodeSeeds.
func verificationCodeSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"@type":"PushVerification","pushSubscriptionId":"x","verificationCode":"c"}`))
}

func TestVerificationCodeSeeds(t *testing.T) {
	verificationCodeSeeds(t, func(b []byte) { checkVerificationCode(t, b) })
}

func checkVerificationCode(t *testing.T, b []byte) { _ = VerificationCode(b, "x") }

// setAnswerSeeds are FuzzSetAnswer's seeds, run as unit cases by TestSetAnswerSeeds.
func setAnswerSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"methodResponses":[["PushSubscription/set",{"created":{"c1":{"id":"a"}}},"0"]]}`))
}

func TestSetAnswerSeeds(t *testing.T) {
	setAnswerSeeds(t, func(b []byte) { checkSetAnswer(t, b) })
}

func checkSetAnswer(t *testing.T, b []byte) { _, _ = readSet(b) }

// endpointOfSeeds are FuzzEndpointOf's seeds, run as unit cases by TestEndpointOfSeeds.
func endpointOfSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"mail.example.org", "mail.example.org:443", "127.0.0.1:8080", "[::1]:99",
		"mail.example.org:99999", "mail.example.org:0", "user@host", "host/path", "host?q", ":443", ""} {
		add(seed)
	}
}

func TestEndpointOfSeeds(t *testing.T) {
	endpointOfSeeds(t, func(text string) { checkEndpointOf(t, text) })
}

func checkEndpointOf(t *testing.T, text string) {
	e, err := endpointOf(text)
	if err != nil {
		return
	}
	if e.host == "" || e.host != strings.ToLower(e.host) {
		t.Fatalf("%q: host %q", text, e.host)
	}
	if p := e.effectivePort(); p < 1 || p > 65535 {
		t.Fatalf("%q: port %d", text, p)
	}
}

// sessionBodyRig sets up what FuzzSessionBody reads against, hands its seeds to add and gives back
// its check; TestSessionBodySeeds runs the seeds as unit cases.
func sessionBodyRig(f testing.TB, add func(b []byte)) func(*testing.T, []byte) {
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","username":"a"}`))
	e, _ := endpointOf("mail.example.org")
	return func(t *testing.T, b []byte) { _, _ = readSession(b, e) }
}

func TestSessionBodySeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = sessionBodyRig(t, func(b []byte) { cases = append(cases, func() { check(t, b) }) })
	for _, c := range cases {
		c()
	}
}
