// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/store"
)

// The tests of Tests/OutwrightSyncTests/SubscriptionSyncTests.swift and
// SubscriptionCoordinatorTests.swift (but refreshAllRunsSubscriptionsWithoutAccounts, which is the
// coordinator's: services/davsync).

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
			<-letIn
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

func (f *feedServer) mostAtOnce() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.most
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

func TestTheFirstFetchShowsTheEvents(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	standups := startsOf(h.titled("Standup"))
	// 09:00 W. Europe on either side of the October change.
	for _, want := range []string{"2026-10-02T07:00:00Z", "2026-11-13T08:00:00Z"} {
		if !slices.ContainsFunc(standups, utcAt(want).Equal) {
			t.Errorf("no standup at %s: %v", want, standups)
		}
	}
	for _, gone := range []string{"2026-10-16T07:00:00Z", "2026-11-06T08:00:00Z"} {
		if slices.ContainsFunc(standups, utcAt(gone).Equal) {
			t.Errorf("a standup at %s", gone)
		}
	}
	if moved := startsOf(h.titled("Standup moved")); len(moved) != 1 || !moved[0].Equal(utcAt("2026-11-06T12:00:00Z")) {
		t.Errorf("moved %v", moved)
	}
	if c := h.titled("Conference"); len(c) == 0 || c[0].Occurrence.AllDayStart != 20_261_120 {
		t.Errorf("conference %v", c)
	}
	if len(h.titled("Broken")) != 0 {
		t.Error("an event without a UID was kept")
	}
	for _, o := range h.occurrences() {
		if o.IsEditable || o.IsInvitation {
			t.Errorf("%q editable or an invitation", o.Occurrence.Details.Title)
		}
	}
	if f := h.subscription().FetchedAt; f == nil || !f.Equal(syncNow) {
		t.Errorf("fetched at %v", f)
	}
}

func TestAFeedsAlarmsAreIgnored(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	if r := h.titled("Review"); len(r) != 1 || r[0].Occurrence.Details.Reminder != nil {
		t.Fatalf("review %+v", r)
	}
}

func TestAnUnchangedBodyKeepsTheEvents(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	before := h.occurrences()
	h.clock.mu.Lock()
	h.clock.now = h.clock.now.Add(144 * time.Minute)
	h.clock.mu.Unlock()
	h.must(h.sync(true))
	if after := h.occurrences(); !slices.EqualFunc(after, before, sameOccurrence) {
		t.Error("the events changed")
	}
	if f := h.subscription().FetchedAt; f == nil || !f.Equal(h.clock.Now()) {
		t.Errorf("fetched at %v", f)
	}
	if h.feed.count() != 2 {
		t.Errorf("%d fetches", h.feed.count())
	}
}

func TestAChangedBodyMovesAndRemoves(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	moved := strings.ReplaceAll(fakes.FeedReview, "20261110T1", "20261112T1")
	h.feed.answer(200, feedOf(fakes.FeedStandup, fakes.FeedStandupMoved, moved), nil)
	h.must(h.sync(true))
	if r := startsOf(h.titled("Review")); len(r) != 1 || !r[0].Equal(utcAt("2026-11-12T09:00:00Z")) {
		t.Errorf("review %v", r)
	}
	if len(h.titled("Conference")) != 0 {
		t.Error("the conference stayed")
	}
}

func TestAnETagThen304(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.answer(200, fakes.WorkFeed(), map[string]string{"ETag": `"a"`})
	h.must(h.sync(true))
	h.feed.answer(304, nil, nil)
	h.must(h.sync(true))
	if got := h.feed.last().Header.Get("If-None-Match"); got != `"a"` {
		t.Errorf("If-None-Match %q", got)
	}
	if len(h.titled("Review")) != 1 {
		t.Error("the review went")
	}
}

func TestFailuresAreRecordedAndTheEventsKept(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	h.feed.answer(404, nil, nil)
	expectFailure(t, h.sync(true), model.FailureUnpublished)
	if f := h.subscription().Failure; f != model.FailureUnpublished {
		t.Errorf("failure %q", f)
	}
	if len(h.titled("Review")) != 1 {
		t.Error("the review went")
	}
	h.feed.answer(401, nil, nil)
	expectFailure(t, h.sync(true), model.FailureUnshared)
	if f := h.subscription().Failure; f != model.FailureUnshared {
		t.Errorf("failure %q", f)
	}
}

func TestAnHTMLBodyKeepsTheEvents(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	h.feed.answer(200, []byte("<html><body>Sign in</body></html>"), nil)
	expectFailure(t, h.sync(true), model.FailureNotCalendar)
	if len(h.titled("Review")) != 1 {
		t.Error("the review went")
	}
}

func TestAnEmptyCalendarRemovesTheEvents(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	h.feed.answer(200, feedOf(), nil)
	h.must(h.sync(true))
	if o := h.occurrences(); len(o) != 0 {
		t.Errorf("%d left", len(o))
	}
}

func TestAnOversizedBodyIsTooLarge(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.answer(200, make([]byte, dav.MaxResponseBytes+1), nil)
	expectFailure(t, h.sync(true), model.FailureTooLarge)
}

// The plan's own test: a feed answering with 50 MB is refused as too large, and what was held stays.
func TestA50MBFeedIsRefused(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	h.feed.answer(200, bytes.Repeat([]byte("BEGIN:VCALENDAR\r\n"), 50<<20/17), nil)
	expectFailure(t, h.sync(true), model.FailureTooLarge)
	if f := h.subscription().Failure; f != model.FailureTooLarge {
		t.Errorf("failure %q", f)
	}
	if len(h.titled("Review")) != 1 {
		t.Error("the review went")
	}
}

func TestAFetchWithinTheIntervalIsSkipped(t *testing.T) {
	h := withSubscription(t, true)
	h.must(h.sync(true))
	h.clock.mu.Lock()
	h.clock.now = h.clock.now.Add(10 * time.Minute)
	h.clock.mu.Unlock()
	h.must(h.sync(false))
	if h.feed.count() != 1 {
		t.Errorf("%d fetches within the interval", h.feed.count())
	}
	h.clock.mu.Lock()
	h.clock.now = h.clock.now.Add(25 * time.Minute)
	h.clock.mu.Unlock()
	h.must(h.sync(false))
	if h.feed.count() != 2 {
		t.Errorf("%d fetches past the interval", h.feed.count())
	}
}

func TestAMovedWindowReadsAnUnchangedFileAgain(t *testing.T) {
	h := withSubscription(t, true)
	far := fakes.FeedEvent([]string{"UID:far", "DTSTAMP:20260901T000000Z", "DTSTART:20290106T100000Z", "SUMMARY:Far"})
	h.feed.answer(200, feedOf(fakes.FeedReview, far), nil)
	h.must(h.sync(true))
	if len(h.titled("Far")) != 0 {
		t.Fatal("far held before the window reached it")
	}
	h.clock.advance(92)
	h.must(h.sync(true))
	if len(h.titled("Far")) != 1 {
		t.Error("far not held once the window reached it")
	}
}

func TestTheAddressIsNeverStored(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.answer(404, nil, nil)
	err := h.sync(true)
	if err == nil {
		t.Fatal("no error")
	}
	held, serr := h.store.Subscriptions(h.ctx)
	h.must(serr)
	calendars, cerr := h.store.AllCalendars(h.ctx)
	h.must(cerr)
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", held), fmt.Sprintf("%+v", calendars)} {
		if strings.Contains(text, "s3cr3t-path") {
			t.Errorf("the address in %q", text)
		}
	}
}

func TestNoAddress(t *testing.T) {
	h := withSubscription(t, false)
	expectFailure(t, h.sync(true), model.FailureNoAddress)
	if h.feed.count() != 0 {
		t.Error("fetched")
	}
	if f := h.subscription().Failure; f != model.FailureNoAddress {
		t.Errorf("failure %q", f)
	}
}

func TestACancelledSyncRecordsNothing(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.hold(t)
	ctx, cancel := context.WithCancel(h.ctx)
	ended := make(chan error, 1)
	go func() { ended <- h.subs.Sync(ctx, h.subscription(), true) }()
	wait.Until(t, "the fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
	cancel()
	wait.Recv(t, "the cancelled sync's end", ended)
	if s := h.subscription(); s.Failure != "" || s.FetchedAt != nil {
		t.Errorf("recorded %+v", s)
	}
}

// SubscriptionCoordinatorTests.refreshOneIsForced.
func TestRefreshingOneIsForced(t *testing.T) {
	h := withSubscription(t, true)
	h.subs.Refresh(h.ctx, h.cal)
	h.subs.Refresh(h.ctx, h.cal)
	if h.feed.count() != 2 {
		t.Errorf("%d fetches", h.feed.count())
	}
}

func TestAPreviewReadsTheNameAndCount(t *testing.T) {
	h := withSubscription(t, true)
	address, ok := dav.FeedAddress(h.feed.url)
	if !ok {
		t.Fatal("not an address")
	}
	preview, err := h.subs.Preview(h.ctx, address)
	h.must(err)
	if preview != (SubscriptionPreview{Name: "Work", Events: 3}) {
		t.Errorf("preview %+v", preview)
	}
	h.feed.answer(404, nil, nil)
	_, err = h.subs.Preview(h.ctx, address)
	expectFailure(t, err, model.FailureUnpublished)
	if f := h.subscription().FetchedAt; f != nil {
		t.Error("a preview kept something")
	}
}

func TestRefreshingNowWaitsForARunningFetchThenFetches(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.hold(t)
	background := make(chan struct{})
	go func() {
		h.subs.RefreshAll(h.ctx, true)
		close(background)
	}()
	wait.Until(t, "the background fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
	now := make(chan error, 1)
	go func() { now <- h.subs.Refresh(h.ctx, h.cal) }()
	wait.Until(t, "the refresh waiting for the running fetch", func() bool { return h.subs.waitingRuns.Load() == 1 })
	h.feed.letAllIn()
	h.must(wait.Recv(t, "the refresh's end", now))
	wait.Recv(t, "the background fetch's end", background)
	if h.feed.count() != 2 {
		t.Errorf("%d fetches", h.feed.count())
	}
}

// An unforced refresh finds a fetch under way enough.
func TestAnUnforcedRefreshLeavesItToTheRunningFetch(t *testing.T) {
	h := withSubscription(t, true)
	h.feed.hold(t)
	background := make(chan struct{})
	go func() {
		_ = h.subs.Refresh(h.ctx, h.cal)
		close(background)
	}()
	wait.Until(t, "the running fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
	all := make(chan struct{})
	go func() {
		h.subs.RefreshAll(h.ctx, false)
		close(all)
	}()
	wait.Until(t, "the unforced refresh waiting for the running fetch", func() bool { return h.subs.waitingRuns.Load() == 1 })
	h.feed.letAllIn()
	wait.Recv(t, "the unforced refresh's end", all)
	wait.Recv(t, "the running fetch's end", background)
	if h.feed.count() != 1 {
		t.Errorf("%d fetches", h.feed.count())
	}
}

func TestSubscriptionsAreFetchedSideBySide(t *testing.T) {
	h := withSubscription(t, true)
	for i := range 5 {
		key := fmt.Sprintf("more%d", i)
		_, err := h.store.AddSubscription(h.ctx, key, "127.0.0.1", fmt.Sprintf("More %d", i), nil)
		h.must(err)
		h.must(h.secrets.Set(SubscriptionKey(key), model.NewSecret(h.feed.url)))
	}
	// Every fetch is held at the server, and let in one at a time only once as many are out as may
	// be: a fetch begun beside them is seen at once.
	h.feed.hold(t)
	done := make(chan struct{})
	go func() {
		h.subs.RefreshAll(h.ctx, true)
		close(done)
	}()
	for left := 6; left > 0; left-- {
		wait.Until(t, "the subscriptions fetched side by side", func() bool { return h.feed.heldNow() == min(SubscriptionsAtOnce, left) })
		h.feed.letOneIn()
	}
	wait.Recv(t, "the refresh's end", done)
	if h.feed.count() != 6 {
		t.Errorf("%d fetches", h.feed.count())
	}
	if most := h.feed.mostAtOnce(); most <= 1 || most > SubscriptionsAtOnce {
		t.Errorf("%d at once", most)
	}
}
