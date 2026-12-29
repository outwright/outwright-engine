// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/store"
)

// feedServer is a published calendar on loopback: what it answers can change between fetches.
type feedServer struct {
	mu       sync.Mutex
	response httpserver.Response
	requests []httpserver.Request
	// holding: every request is held (in held, oldest first) until the test lets it in.
	holding bool
	held    []chan struct{}
	busy    int
	most    int
	url     string
}

func startFeed(t *testing.T) *feedServer {
	f := &feedServer{response: httpserver.Response{Status: 200, Body: fakes.WorkFeed()}}
	server := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		f.mu.Lock()
		f.requests = append(f.requests, r)
		f.busy++
		f.most = max(f.most, f.busy)
		var letIn chan struct{}
		if f.holding {
			letIn = make(chan struct{})
			f.held = append(f.held, letIn)
		}
		f.mu.Unlock()
		if letIn != nil {
			select {
			case <-letIn:
			case <-wait.Timeout():
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.busy--
		return f.response
	})
	f.url = server.URL + "/s3cr3t-path/calendar.ics"
	return f
}

func (f *feedServer) answer(status int, body []byte, header map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.response = httpserver.Response{Status: status, Body: body, Header: header}
}

func (f *feedServer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *feedServer) last() httpserver.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

// hold holds every request from now on until it is let in, or the test ends.
func (f *feedServer) hold(t *testing.T) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holding = true
	t.Cleanup(f.letAllIn)
}

// letAllIn lets every request held in, and the later ones at once.
func (f *feedServer) letAllIn() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holding = false
	for _, c := range f.held {
		close(c)
	}
	f.held = nil
}

// letOneIn lets the oldest request held in.
func (f *feedServer) letOneIn() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.held) > 0 {
		close(f.held[0])
		f.held = f.held[1:]
	}
}

// heldNow is how many requests are held now.
func (f *feedServer) heldNow() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.held)
}

// subHarness is a store with an account (no CalDAV) and one subscription whose address points at
// a feed server.
type subHarness struct {
	t       *testing.T
	ctx     context.Context
	feed    *feedServer
	store   *store.Store
	secrets *fake.Secrets
	clock   *clock
	cal     model.CalendarID
	subs    *Subscriptions
}

func withSubscription(t *testing.T, address bool) *subHarness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &subHarness{t: t, ctx: context.Background(), feed: startFeed(t), store: st, secrets: &fake.Secrets{},
		clock: &clock{now: syncNow}}
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"}
	h.must(st.SaveAccount(h.ctx, model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)))
	h.cal, err = st.AddSubscription(h.ctx, "k1", "127.0.0.1", "Work", nil)
	h.must(err)
	if address {
		h.must(h.secrets.Set(SubscriptionKey("k1"), model.NewSecret(h.feed.url)))
	}
	h.subs = h.subscriptions()
	return h
}

func (h *subHarness) subscriptions() *Subscriptions {
	return NewSubscriptions(SubscriptionsConfig{Store: h.store, Secrets: h.secrets, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }})
}

func (h *subHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *subHarness) subscription() model.CalendarSubscription {
	h.t.Helper()
	all, err := h.store.Subscriptions(h.ctx)
	h.must(err)
	if len(all) == 0 {
		h.t.Fatal("no subscription")
	}
	return all[0]
}

func (h *subHarness) sync(force bool) error { return h.subs.Sync(h.ctx, h.subscription(), force) }

func (h *subHarness) occurrences() []model.CalendarEvent {
	h.t.Helper()
	now := h.clock.Now()
	all, err := h.store.Occurrences(h.ctx, now.AddDate(0, 0, -400), now.AddDate(0, 0, 1_000), nil)
	h.must(err)
	return all
}

func (h *subHarness) titled(title string) []model.CalendarEvent {
	var out []model.CalendarEvent
	for _, o := range h.occurrences() {
		if o.Occurrence.Details.Title == title {
			out = append(out, o)
		}
	}
	return out
}

func startsOf(events []model.CalendarEvent) []time.Time {
	var out []time.Time
	for _, e := range events {
		out = append(out, e.Occurrence.Start)
	}
	return out
}

func utcAt(text string) time.Time {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		panic(err)
	}
	return t
}

func expectFailure(t *testing.T, err error, want model.SubscriptionFailure) {
	t.Helper()
	var se *SubscriptionError
	if !errors.As(err, &se) || se.Failure != want {
		t.Fatalf("got %v, want %s", err, want)
	}
}

func sameOccurrence(a, b model.CalendarEvent) bool {
	return a.ID == b.ID && a.Occurrence.Start.Equal(b.Occurrence.Start) && a.Occurrence.Details.Title == b.Occurrence.Details.Title
}
func feedOf(components ...string) []byte { return fakes.Feed(components, "Work") }
