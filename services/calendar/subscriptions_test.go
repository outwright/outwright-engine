// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestRemindersAndSubscriptions is one subscribed calendar and its feed: what a fetch brings, what
// the feed's trouble leaves, how often and how many fetches run. The reminders it shares a name
// with are planned in reminders_test.go.
func TestRemindersAndSubscriptions(t *testing.T) {
	h := withSubscription(t, true)

	if !t.Run("the first fetch shows the feed's events, read-only, as the feed places them; its alarms are ignored", func(t *testing.T) {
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
		if review := h.titled("Review"); len(review) != 1 || review[0].Occurrence.Details.Reminder != nil || len(h.titled("Broken")) != 0 {
			t.Errorf("review %+v, broken %d", review, len(h.titled("Broken")))
		}
		for _, o := range h.occurrences() {
			if o.IsEditable || o.IsInvitation {
				t.Errorf("%q editable or an invitation", o.Occurrence.Details.Title)
			}
		}
		if f := h.subscription().FetchedAt; f == nil || !f.Equal(syncNow) {
			t.Errorf("fetched at %v", f)
		}
	}) {
		return
	}

	if !t.Run("an unchanged body keeps the events, a fetch within the interval is skipped, and the validators let the server answer 304", func(t *testing.T) {
		before := h.occurrences()
		fetches := h.feed.count()
		h.clock.pass(10 * time.Minute)
		h.must(h.sync(false))
		if h.feed.count() != fetches {
			t.Errorf("%d fetches within the interval", h.feed.count()-fetches)
		}
		h.clock.pass(144 * time.Minute)
		h.must(h.sync(false))
		if after := h.occurrences(); !slices.EqualFunc(after, before, sameOccurrence) || h.feed.count() != fetches+1 {
			t.Errorf("the events changed, or %d fetches past the interval", h.feed.count()-fetches)
		}
		if f := h.subscription().FetchedAt; f == nil || !f.Equal(h.clock.Now()) {
			t.Errorf("fetched at %v", f)
		}
		h.feed.answer(200, fakes.WorkFeed(), map[string]string{"ETag": `"a"`})
		h.must(h.sync(true))
		h.feed.answer(304, nil, nil)
		h.must(h.sync(true))
		if got := h.feed.last().Header.Get("If-None-Match"); got != `"a"` || len(h.titled("Review")) != 1 {
			t.Errorf("If-None-Match %q", got)
		}
	}) {
		return
	}

	if !t.Run("a changed body moves and removes, an empty calendar removes everything, and a moved window reads an unchanged file again", func(t *testing.T) {
		moved := strings.ReplaceAll(fakes.FeedReview, "20261110T1", "20261112T1")
		h.feed.answer(200, feedOf(fakes.FeedStandup, fakes.FeedStandupMoved, moved), nil)
		h.must(h.sync(true))
		if r := startsOf(h.titled("Review")); len(r) != 1 || !r[0].Equal(utcAt("2026-11-12T09:00:00Z")) || len(h.titled("Conference")) != 0 {
			t.Errorf("review %v", r)
		}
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
		h.feed.answer(200, feedOf(), nil)
		h.must(h.sync(true))
		if o := h.occurrences(); len(o) != 0 {
			t.Errorf("%d left", len(o))
		}
	}) {
		return
	}

	if !t.Run("a failing feed is recorded with its failure and the events are kept; the address is never stored", func(t *testing.T) {
		h.feed.answer(200, fakes.WorkFeed(), nil)
		h.must(h.sync(true))
		for _, c := range []struct {
			status int
			body   []byte
			want   model.SubscriptionFailure
		}{
			{404, nil, model.FailureUnpublished},
			{401, nil, model.FailureUnshared},
			{200, []byte("<html><body>Sign in</body></html>"), model.FailureNotCalendar},
			{200, make([]byte, dav.MaxResponseBytes+1), model.FailureTooLarge},
		} {
			h.feed.answer(c.status, c.body, nil)
			err := h.sync(true)
			expectFailure(t, err, c.want)
			if f := h.subscription().Failure; f != c.want || len(h.titled("Review")) != 1 {
				t.Errorf("failure %q, review %d", f, len(h.titled("Review")))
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
	}) {
		return
	}

	if !t.Run("a preview reads the name and the count and keeps nothing; an address that is not there is no fetch", func(t *testing.T) {
		h.feed.answer(200, fakes.WorkFeed(), nil)
		address, ok := dav.FeedAddress(h.feed.url)
		if !ok {
			t.Fatal("not an address")
		}
		before := h.subscription().FetchedAt
		preview, err := h.subs.Preview(h.ctx, address)
		h.must(err)
		if preview != (SubscriptionPreview{Name: "Work", Events: 3}) || !h.subscription().FetchedAt.Equal(*before) {
			t.Errorf("preview %+v", preview)
		}
		h.feed.answer(404, nil, nil)
		_, err = h.subs.Preview(h.ctx, address)
		expectFailure(t, err, model.FailureUnpublished)
		// A subscription without its address in the secret store is a failure and no fetch.
		without, err := h.store.AddSubscription(h.ctx, "k0", "127.0.0.1", "Without", nil)
		h.must(err)
		fetches := h.feed.count()
		all, err := h.store.Subscriptions(h.ctx)
		h.must(err)
		for _, s := range all {
			if s.Calendar.ID == without {
				expectFailure(t, h.subs.Sync(h.ctx, s, true), model.FailureNoAddress)
			}
		}
		if h.feed.count() != fetches {
			t.Error("fetched without an address")
		}
		if _, _, err := h.store.RemoveSubscription(h.ctx, without); err != nil {
			t.Fatal(err)
		}
		h.feed.answer(200, fakes.WorkFeed(), nil)
	}) {
		return
	}

	if !t.Run("a cancelled sync records nothing, a forced refresh waits for a running fetch and fetches, an unforced one leaves it to the running fetch", func(t *testing.T) {
		h.must(h.sync(true))
		recorded := h.subscription()
		h.feed.hold(t)
		ctx, cancel := context.WithCancel(h.ctx)
		ended := make(chan error, 1)
		go func() { ended <- h.subs.Sync(ctx, h.subscription(), true) }()
		wait.Until(t, "the fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
		cancel()
		wait.Recv(t, "the cancelled sync's end", ended)
		if s := h.subscription(); s.Failure != recorded.Failure || !s.FetchedAt.Equal(*recorded.FetchedAt) {
			t.Errorf("recorded %+v", s)
		}
		h.feed.letAllIn()

		fetches := h.feed.count()
		h.feed.hold(t)
		background := make(chan struct{})
		go func() { h.subs.RefreshAll(h.ctx, true); close(background) }()
		wait.Until(t, "the background fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
		now := make(chan error, 1)
		go func() { now <- h.subs.Refresh(h.ctx, h.cal) }()
		wait.Until(t, "the refresh waiting for the running fetch", func() bool { return h.subs.waitingRuns.Load() == 1 })
		h.feed.letAllIn()
		h.must(wait.Recv(t, "the refresh's end", now))
		wait.Recv(t, "the background fetch's end", background)
		if h.feed.count()-fetches != 2 {
			t.Errorf("%d fetches", h.feed.count()-fetches)
		}

		fetches = h.feed.count()
		h.feed.hold(t)
		running := make(chan struct{})
		go func() { _ = h.subs.Refresh(h.ctx, h.cal); close(running) }()
		wait.Until(t, "the running fetch held at the server", func() bool { return h.feed.heldNow() == 1 })
		all := make(chan struct{})
		go func() { h.subs.RefreshAll(h.ctx, false); close(all) }()
		wait.Until(t, "the unforced refresh waiting for the running fetch", func() bool { return h.subs.waitingRuns.Load() == 1 })
		h.feed.letAllIn()
		wait.Recv(t, "the unforced refresh's end", all)
		wait.Recv(t, "the running fetch's end", running)
		if h.feed.count()-fetches != 1 {
			t.Errorf("%d fetches", h.feed.count()-fetches)
		}
	}) {
		return
	}

	t.Run("subscriptions are fetched side by side, never more than the limit at once", func(t *testing.T) {
		for i := range 5 {
			key := fmt.Sprintf("more%d", i)
			_, err := h.store.AddSubscription(h.ctx, key, "127.0.0.1", fmt.Sprintf("More %d", i), nil)
			h.must(err)
			h.must(h.secrets.Set(SubscriptionKey(key), model.NewSecret(h.feed.url)))
		}
		fetches := h.feed.count()
		h.feed.hold(t)
		done := make(chan struct{})
		go func() { h.subs.RefreshAll(h.ctx, true); close(done) }()
		for left := 6; left > 0; left-- {
			wait.Until(t, "the subscriptions fetched side by side", func() bool { return h.feed.heldNow() == min(SubscriptionsAtOnce, left) })
			h.feed.letOneIn()
		}
		wait.Recv(t, "the refresh's end", done)
		if h.feed.count()-fetches != 6 {
			t.Errorf("%d fetches", h.feed.count()-fetches)
		}
	})
}
