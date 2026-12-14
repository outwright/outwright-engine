// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
)

// renewals counts the renewals a client asked for, and holds the token it hands out.
type renewals struct {
	mu    sync.Mutex
	count int
	token string
}

func (r *renewals) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

func (r *renewals) setToken(t string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.token = t
}

// waits is the servers' pauses of a test's client, on a clock of its own: each wait moves the clock
// on and is over at once, and is kept.
type waits struct {
	mu     sync.Mutex
	now    time.Time
	took   []time.Duration
	pauses *retry.Waits
}

func newWaits() *waits {
	w := &waits{now: time.Unix(1e9, 0)}
	w.pauses = &retry.Waits{
		Jitter: func(n int64) int64 { return n - 1 },
		Now: func() time.Time {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.now
		},
		After: func(d time.Duration, f func()) func() bool {
			w.mu.Lock()
			w.took = append(w.took, d)
			w.now = w.now.Add(d)
			w.mu.Unlock()
			f()
			return func() bool { return false }
		},
	}
	return w
}

func (w *waits) all() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.took)
}

// withGraph is a fake Graph server and a client for it whose token is renewals.token; a renewal
// makes it "token-2".
func withGraph(t *testing.T) (*graphserver.Server, *Client, *renewals) {
	t.Helper()
	server, client, r, _ := withGraphWaits(t)
	return server, client, r
}

// withGraphWaits is withGraph, its client's waits for a throttling server on w.
func withGraphWaits(t *testing.T) (*graphserver.Server, *Client, *renewals, *waits) {
	t.Helper()
	server := graphserver.Start(t)
	r := &renewals{token: "token-1"}
	client, err := NewClient(server.URL,
		func(context.Context) (model.Secret, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return model.NewSecret(r.token), nil
		},
		func(context.Context, model.Secret) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.count++
			r.token = "token-2"
			return true
		})
	if err != nil {
		t.Fatal(err)
	}
	w := newWaits()
	client.HTTP = httpx.New(httpx.Config{Dial: 10 * time.Second, Waits: w.pauses})
	client.waits = w.pauses
	return server, client, r, w
}

func jsonOf(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func object(t testing.TB, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not a JSON object: %v", err)
	}
	return m
}

// fullContact is a Graph contact with every property the app maps, plus one it does not
// (nickName).
func fullContact() map[string]any {
	return map[string]any{
		"givenName": "Maja", "surname": "Ek", "displayName": "Maja Ek", "companyName": "Ek AB",
		"personalNotes": "Met in Lund", "jobTitle": "Chief", "nickName": "Majsan",
		"emailAddresses": []any{map[string]any{"name": "Maja", "address": "maja@example.org"}, map[string]any{"address": "ek@example.org"}},
		"mobilePhone":    "+46 70 111", "businessPhones": []any{"+46 8 222"}, "homePhones": []any{"+46 8 333", "+46 8 444"},
		"homeAddress": map[string]any{"street": "Storgatan 1", "city": "Lund", "state": "", "postalCode": "222 22",
			"countryOrRegion": "Sweden"},
		"businessAddress": map[string]any{},
	}
}

// lastRequest is the last request whose path contains piece.
func lastRequest(t testing.TB, s *graphserver.Server, piece string) graphserver.Request {
	t.Helper()
	all := s.Requests()
	for i := len(all) - 1; i >= 0; i-- {
		if strings.Contains(all[i].Path, piece) {
			return all[i]
		}
	}
	t.Fatalf("no request to %q", piece)
	return graphserver.Request{}
}

// queryOf is the query of the last request whose path contains piece.
func queryOf(t testing.TB, s *graphserver.Server, piece string) url.Values {
	t.Helper()
	u, err := url.Parse("http://x" + lastRequest(t, s, piece).Path)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// isKind is whether err is a graph *Error of kind k.
func isKind(err error, k Kind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == k
}
