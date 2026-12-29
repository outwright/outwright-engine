// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/fakes/graphserver"
)

// withMail is a fake Graph and a client whose waits are recorded.
func withMail(t *testing.T) (*graphserver.Server, *Client, *waits) {
	t.Helper()
	server, client, _, w := withGraphWaits(t)
	return server, client, w
}

var day = utcDay(2026, 11, 20)

func utcDay(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 9, 0, 0, 0, time.UTC) }

func mailOn(subject string, at time.Time) graphserver.MailMessage {
	return graphserver.MailMessage{Subject: subject, From: "bo@example.org", To: []string{"me@example.org"}, Received: at,
		InternetMessageID: "<" + strings.ReplaceAll(subject, " ", ".") + "@example.org>", ConversationID: "conv-" + subject,
		Headers: [][2]string{{"Message-ID", "<" + subject + "@example.org>"}, {"Subject", subject}}}
}

// batchBodies is the sub-requests of every $batch the client posted.
func batchBodies(t *testing.T, s *graphserver.Server) [][]map[string]any {
	t.Helper()
	var out [][]map[string]any
	for _, r := range s.Requests() {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.Path, "$batch") {
			continue
		}
		list, _ := object(t, r.Body)["requests"].([]any)
		var subs []map[string]any
		for _, item := range list {
			m, _ := item.(map[string]any)
			subs = append(subs, m)
		}
		out = append(out, subs)
	}
	return out
}

// olderMail is the first n messages MailOlder lists.
func olderMail(client *Client, folder string, before time.Time, inclusive bool, n int) ([]MailMessage, error) {
	var found []MailMessage
	_, err := client.MailOlder(context.Background(), folder, before, inclusive, n, func(page []MailMessage) (bool, error) {
		found = append(found, page[:min(len(page), n-len(found))]...)
		return len(found) < n, nil
	})
	return found, err
}

// withUploads is withMail with upload sessions allowed to the fake's loopback host.
func withUploads(t *testing.T) (*graphserver.Server, *Client) {
	t.Helper()
	server, client, _ := withMail(t)
	client.uploadAllowed = func(u *url.URL) bool { return httpx.IsLoopback(u.Hostname()) }
	return server, client
}

// graphCallsAskImmutableIDs fails t for a request to Graph without Prefer: IdType="ImmutableId".
func graphCallsAskImmutableIDs(t *testing.T, s *graphserver.Server) {
	t.Helper()
	for _, r := range s.Requests() {
		if strings.HasPrefix(r.Path, "/v1.0/") && !strings.Contains(strings.Join(r.Header.Values("Prefer"), ","), `IdType="ImmutableId"`) {
			t.Errorf("%s %s without immutable ids", r.Method, r.Path)
		}
	}
}

var plainMIME = []byte("From: me@example.org\r\nTo: bo@example.org\r\nBcc: hidden@example.org\r\nSubject: hi\r\n\r\nhello\r\n")

// pseudoBytes is n bytes that are not all alike.
func pseudoBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func largeDraft(sizes ...int) OutgoingParts {
	p := OutgoingParts{Subject: "big", From: &MailAddress{Email: "me@example.org"},
		To: []MailAddress{{Name: "Bo", Email: "bo@example.org"}}, Bcc: []MailAddress{{Email: "hidden@example.org"}},
		BodyText: "see attached", Headers: map[string]string{"X-Mailer": "Outwright"}}
	for i, n := range sizes {
		p.Attachments = append(p.Attachments, OutgoingAttachment{Name: fmt.Sprintf("file%d.bin", i),
			ContentType: "application/octet-stream", Data: pseudoBytes(n)})
	}
	return p
}

const eventCreateID = "0d9c7a52-5a8b-4a8e-9bb3-6b0d2f7c1e44"

// weeklySeries is a weekly series on Mondays at 08:00 UTC from 2026-03-02, ten times.
func weeklySeries() map[string]any {
	return map[string]any{
		"subject": "Standup", "start": map[string]any{"dateTime": "2026-03-02T08:00:00.0000000", "timeZone": "UTC"},
		"end":                   map[string]any{"dateTime": "2026-03-02T08:15:00.0000000", "timeZone": "UTC"},
		"originalStartTimeZone": "W. Europe Standard Time",
		"recurrence": map[string]any{
			"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"},
			"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 10},
		},
	}
}

func singleEvent() map[string]any {
	return map[string]any{
		"subject": "Lunch", "body": map[string]any{"contentType": "text", "content": "At noon"},
		"start": map[string]any{"dateTime": "2026-03-04T11:00:00.0000000", "timeZone": "UTC"},
		"end":   map[string]any{"dateTime": "2026-03-04T12:00:00.0000000", "timeZone": "UTC"},
	}
}

func utc(t testing.TB, text string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func cal(id string) Calendar { return Calendar{ID: id, CanEdit: true} }

const contactCreateID = "6f1c2c8e-0b6a-4c52-9a6e-3d2f4f0e9b11"

// arbitraryJSON is n answers: half random bytes, half random runs of JSON pieces.
func arbitraryJSON(n int, pieces []string) [][]byte {
	r := rand.New(rand.NewPCG(1, 2))
	out := make([][]byte, 0, n)
	for range n {
		if r.IntN(2) == 0 {
			b := make([]byte, r.IntN(64))
			for i := range b {
				b[i] = byte(r.UintN(256))
			}
			out = append(out, b)
			continue
		}
		var sb strings.Builder
		for range r.IntN(24) {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		out = append(out, []byte(sb.String()))
	}
	return out
}

// notSent is a transport whose every request ended waiting out its server's pause, unsent.
type notSent struct{}

func (notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.Canceled)
}

// redirecting is a server that redirects every request to another one, and how often that other
// one was reached.
func redirecting(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(200)
	}))
	t.Cleanup(elsewhere.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	return srv, &reached
}

// meAddressesSeeds are FuzzMeAddresses's seeds.
func meAddressesSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"mail":"a@example.org","proxyAddresses":["SMTP:a@example.org","smtp:b@example.org"]}`))
	add([]byte(`{"proxyAddresses":[7,null,"smtp:"]}`))
}

func checkMeAddresses(t *testing.T, b []byte) { _, _ = parseMe(b) }

// subscriptionAnswerSeeds are FuzzSubscriptionAnswer's seeds.
func subscriptionAnswerSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"id":"s1","resource":"me/messages","changeType":"created","notificationUrl":"https://a/b","expirationDateTime":"2026-11-20T18:23:45.9Z"}`))
	add([]byte(`{"value":[{"id":"x","notificationUrl":"http://127.0.0.1/x"}]}`))
}

func checkSubscriptionAnswer(t *testing.T, b []byte) {
	if _, err := subscriptionOf(b); err != nil && !errors.Is(err, ErrMalformed) {
		t.Fatalf("not malformed: %v", err)
	}
	if _, err := subscriptionPage(b); err != nil && !errors.Is(err, ErrMalformed) {
		t.Fatalf("not malformed: %v", err)
	}
}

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

func createUntil(c *Client, target, resource string, expires time.Time) (Subscription, error) {
	return c.CreateSubscription(context.Background(), SubscriptionRequest{Resource: resource, ChangeType: "created",
		NotificationURL: target, LifecycleURL: target + "/lifecycle", ClientState: "state-1"}, expires)
}
