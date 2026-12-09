// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// The tests of Tests/OutwrightGraphTests/GraphSubscriptionTests.swift: change-notification
// subscriptions.

var ctx = context.Background()

const inboxResource = "me/mailFolders('inbox')/messages"

// endpoint is a notification endpoint on loopback: it echoes Graph's validation token (unless told
// not to) and keeps the notifications posted to it.
type endpoint struct {
	srv   *httptest.Server
	mu    sync.Mutex
	echo  bool
	posts [][]byte
}

func startEndpoint(t *testing.T) *endpoint {
	t.Helper()
	e := &endpoint{echo: true}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		defer e.mu.Unlock()
		if token := r.URL.Query().Get("validationToken"); token != "" {
			if !e.echo {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(token))
			return
		}
		e.posts = append(e.posts, body)
		w.WriteHeader(202)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *endpoint) url() string { return e.srv.URL + "/v1/graph/channel-1" }

func createOn(c *Client, target, resource string) (Subscription, error) {
	return createUntil(c, target, resource, time.Now().Add(10_070*time.Minute))
}

func createUntil(c *Client, target, resource string, expires time.Time) (Subscription, error) {
	return c.CreateSubscription(ctx, SubscriptionRequest{Resource: resource, ChangeType: "created",
		NotificationURL: target, LifecycleURL: target + "/lifecycle", ClientState: "state-1"}, expires)
}

func TestCreateSubscriptionValidatesAndReturnsIt(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	asked := time.Now().Add(10_070 * time.Minute).Truncate(time.Second)
	made, err := createUntil(c, e.url(), inboxResource, asked)
	if err != nil {
		t.Fatal(err)
	}
	if made.Resource != inboxResource || made.ChangeType != "created" || made.NotificationURL != e.url() {
		t.Fatalf("made %+v", made)
	}
	if !made.Expires.Equal(asked) {
		t.Fatalf("expires %v, asked %v", made.Expires, asked)
	}
	if got := server.Subscriptions(); len(got) != 1 || got[0].ID != made.ID {
		t.Fatalf("server has %+v", got)
	}
	server.DeliverNewMail()
	e.mu.Lock()
	defer e.mu.Unlock()
	var note struct {
		Value []struct {
			ClientState    string `json:"clientState"`
			SubscriptionID string `json:"subscriptionId"`
		} `json:"value"`
	}
	if len(e.posts) != 1 || json.Unmarshal(e.posts[0], &note) != nil || len(note.Value) != 1 ||
		note.Value[0].ClientState != "state-1" || note.Value[0].SubscriptionID != made.ID {
		t.Fatalf("posts %q", e.posts)
	}
}

func TestADuplicateSubscriptionIsConflict(t *testing.T) {
	e := startEndpoint(t)
	_, c, _ := withGraph(t)
	if _, err := createOn(c, e.url(), inboxResource); err != nil {
		t.Fatal(err)
	}
	if _, err := createOn(c, e.url(), inboxResource); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v", err)
	}
}

func TestAnUnechoedValidationFailsTheCreate(t *testing.T) {
	e := startEndpoint(t)
	e.echo = false
	server, c, _ := withGraph(t)
	if _, err := createOn(c, e.url(), inboxResource); !errors.Is(err, &Error{Kind: KindStatus, Status: 400}) {
		t.Fatalf("got %v", err)
	}
	if len(server.Subscriptions()) != 0 {
		t.Fatal("made anyway")
	}
}

func TestAForbiddenCreateIsForbidden(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	server.RefuseSubscriptions(403)
	if _, err := createOn(c, e.url(), inboxResource); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v", err)
	}
}

func TestAPlainOffLoopbackURLIsRefused(t *testing.T) {
	server, c, _ := withGraph(t)
	if _, err := createOn(c, "http://relay.example.org/v1/graph/c", inboxResource); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v", err)
	}
	if len(server.Requests()) != 0 {
		t.Fatal("sent anyway")
	}
}

func TestRenewSubscriptionMovesTheExpiry(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	made, err := createOn(c, e.url(), inboxResource)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(10_000 * time.Minute)
	expires, err := c.RenewSubscription(ctx, made.ID, later)
	if err != nil || expires.Sub(later).Abs() > time.Second {
		t.Fatalf("got %v, %v", expires, err)
	}
	if got := server.Subscriptions()[0].Expires; got.Sub(later).Abs() > time.Second {
		t.Fatalf("server has %v", got)
	}
}

func TestAMissingSubscriptionIsNotFound(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	made, err := createOn(c, e.url(), inboxResource)
	if err != nil {
		t.Fatal(err)
	}
	server.DropSubscriptions()
	if _, err := c.RenewSubscription(ctx, made.ID, time.Now().Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("renew: %v", err)
	}
	if err := c.DeleteSubscription(ctx, made.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
}

func TestDeleteSubscriptionRemovesIt(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	made, err := createOn(c, e.url(), inboxResource)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSubscription(ctx, made.ID); err != nil {
		t.Fatal(err)
	}
	if len(server.Subscriptions()) != 0 {
		t.Fatal("still there")
	}
}

func TestSubscriptionListingReadsEveryPage(t *testing.T) {
	e := startEndpoint(t)
	server, c, _ := withGraph(t)
	server.SetPageSize(1)
	var made []Subscription
	for _, r := range []string{inboxResource, "me/messages", "me/events"} {
		m, err := createOn(c, e.url(), r)
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, m)
	}
	got, err := c.Subscriptions(ctx)
	if err != nil || len(got) != 3 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !slices.EqualFunc(got, made, func(a, b Subscription) bool {
		return a.ID == b.ID && a.Resource == b.Resource && a.Expires.Equal(b.Expires.Truncate(100*time.Nanosecond))
	}) {
		t.Fatalf("got %+v, made %+v", got, made)
	}
}

func TestSubscriptionReadsGraphsSevenDigitFractions(t *testing.T) {
	made, err := subscriptionOf([]byte(`{"id":"s1","resource":"me/messages","changeType":"created",
		"notificationUrl":"https://push.example.org/v1/graph/c","expirationDateTime":"2026-11-20T18:23:45.9356913Z"}`))
	if err != nil || made.Expires.Unix() != 1_795_199_025 {
		t.Fatalf("got %v, %v", made.Expires, err)
	}
}

// subscriptionAnswerSeeds are FuzzSubscriptionAnswer's seeds, run as unit cases by
// TestSubscriptionAnswerSeeds.
func subscriptionAnswerSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"id":"s1","resource":"me/messages","changeType":"created","notificationUrl":"https://a/b","expirationDateTime":"2026-11-20T18:23:45.9Z"}`))
	add([]byte(`{"value":[{"id":"x","notificationUrl":"http://127.0.0.1/x"}]}`))
}

func TestSubscriptionAnswerSeeds(t *testing.T) {
	subscriptionAnswerSeeds(t, func(b []byte) { checkSubscriptionAnswer(t, b) })
}

func checkSubscriptionAnswer(t *testing.T, b []byte) {
	if _, err := subscriptionOf(b); err != nil && !errors.Is(err, ErrMalformed) {
		t.Fatalf("not malformed: %v", err)
	}
	if _, err := subscriptionPage(b); err != nil && !errors.Is(err, ErrMalformed) {
		t.Fatalf("not malformed: %v", err)
	}
}
