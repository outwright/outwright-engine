// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/store"
)

// Subscribed calendars (SubscriptionSyncer.swift, SyncCoordinator+Subscriptions.swift): a
// published iCalendar file fetched without a login, cut into calendar objects by UID, and those
// kept or dropped as a CalDAV listing's would be. Microsoft's feeds (Windows zone names, their
// own properties) read as any other, by ical.ReadFeed.

const (
	// SubscriptionInterval is the least time between two fetches of one subscription, unless the
	// owner asks.
	SubscriptionInterval = 30 * time.Minute
	// SubscriptionsAtOnce is how many subscribed calendars are fetched at once.
	SubscriptionsAtOnce = 4
)

// SubscriptionKey is the secret store's key for the address of the subscription kept under key:
// the address is a secret (it often carries one), only its host is in the store.
func SubscriptionKey(key string) string { return "subscription/" + key }

// SubscriptionError is why a subscribed calendar could not be fetched. It never carries the
// address.
type SubscriptionError struct {
	Failure model.SubscriptionFailure
}

func (e *SubscriptionError) Error() string { return "calendar: subscription " + string(e.Failure) }

// SubscriptionPreview is what a published calendar holds, shown before the owner subscribes.
type SubscriptionPreview struct {
	// Name is its X-WR-CALNAME; empty for none.
	Name string
	// Events is its calendar objects (events by UID).
	Events int
}

// SubscriptionsConfig is what Subscriptions works with.
type SubscriptionsConfig struct {
	Store *store.Store
	// Secrets holds each subscription's address, under SubscriptionKey.
	Secrets platform.Secrets
	// HTTP is the client the feeds are fetched over; nil is dav's own.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Zone is the zone the events are laid out in; nil is time.Local.
	Zone func() *time.Location
}

// Subscriptions keeps the subscribed calendars in step with their published files, one fetch of
// each at a time. A failure is kept with the subscription (the held events stay); a fetch cut
// short records nothing.
type Subscriptions struct {
	cfg SubscriptionsConfig

	mu   sync.Mutex
	runs map[model.CalendarID]chan struct{}
	// waitingRuns is how many fetches wait for one under way now, for the tests to see.
	waitingRuns atomic.Int32
}

// NewSubscriptions is the subscriptions of c's store.
func NewSubscriptions(c SubscriptionsConfig) *Subscriptions {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Zone == nil {
		c.Zone = func() *time.Location { return time.Local }
	}
	return &Subscriptions{cfg: c, runs: map[model.CalendarID]chan struct{}{}}
}

// RefreshAll fetches the subscribed calendars, SubscriptionsAtOnce at a time, each not fetched in
// the last SubscriptionInterval (every one with force). A failure is kept with its subscription.
func (s *Subscriptions) RefreshAll(ctx context.Context, force bool) {
	held, err := s.cfg.Store.Subscriptions(ctx)
	if err != nil {
		return
	}
	slots := make(chan struct{}, SubscriptionsAtOnce)
	var wg sync.WaitGroup
	for _, sub := range held {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			_ = s.fetch(ctx, sub, force)
		})
	}
	wg.Wait()
}

// Refresh fetches one subscribed calendar now (the owner asked), after a fetch already under way.
func (s *Subscriptions) Refresh(ctx context.Context, cal model.CalendarID) error {
	held, err := s.cfg.Store.Subscriptions(ctx)
	if err != nil {
		return storeErr(err)
	}
	for _, sub := range held {
		if sub.Calendar.ID == cal {
			return s.fetch(ctx, sub, true)
		}
	}
	return store.ErrNoSuchCalendar
}

// fetch is one fetch of a subscription at a time: an unforced one finds the running fetch enough,
// a forced one waits for it and fetches again.
func (s *Subscriptions) fetch(ctx context.Context, sub model.CalendarSubscription, force bool) error {
	id := sub.Calendar.ID
	for {
		s.mu.Lock()
		running, busy := s.runs[id]
		if !busy {
			done := make(chan struct{})
			s.runs[id] = done
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				delete(s.runs, id)
				s.mu.Unlock()
				close(done)
			}()
			break
		}
		s.mu.Unlock()
		s.waitingRuns.Add(1)
		select {
		case <-running:
		case <-ctx.Done():
			s.waitingRuns.Add(-1)
			return ctx.Err()
		}
		s.waitingRuns.Add(-1)
		if !force {
			return nil
		}
	}
	if force {
		// What the fetch waited for may have changed it: its validators are read again.
		if fresh, ok := s.current(ctx, id); ok {
			sub = fresh
		}
	}
	return s.Sync(ctx, sub, force)
}

func (s *Subscriptions) current(ctx context.Context, id model.CalendarID) (model.CalendarSubscription, bool) {
	held, err := s.cfg.Store.Subscriptions(ctx)
	if err != nil {
		return model.CalendarSubscription{}, false
	}
	for _, sub := range held {
		if sub.Calendar.ID == id {
			return sub, true
		}
	}
	return model.CalendarSubscription{}, false
}

// Sync fetches the subscription and keeps what changed, unless it was fetched within
// SubscriptionInterval and force is false. A failure is stored with the subscription and returned
// as a *SubscriptionError; a ctx that ended records nothing.
func (s *Subscriptions) Sync(ctx context.Context, sub model.CalendarSubscription, force bool) error {
	at := s.cfg.Now()
	if !force && sub.FetchedAt != nil && at.Sub(*sub.FetchedAt) < SubscriptionInterval {
		return nil
	}
	failure := s.run(ctx, sub.Calendar.ID, sub.Key, at)
	if failure == "" {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.cfg.Store.SetSubscriptionFailure(ctx, sub.Calendar.ID, failure, at); err != nil {
		return storeErr(err)
	}
	return &SubscriptionError{Failure: failure}
}

// Preview fetches and reads the published calendar at u once, keeping nothing.
func (s *Subscriptions) Preview(ctx context.Context, u *url.URL) (SubscriptionPreview, error) {
	answer, err := dav.FeedClient{HTTP: s.cfg.HTTP}.Fetch(ctx, u, "", "")
	if err != nil {
		return SubscriptionPreview{}, &SubscriptionError{Failure: feedFailure(err)}
	}
	if answer.Unchanged {
		return SubscriptionPreview{}, &SubscriptionError{Failure: model.FailureServer}
	}
	split, err := ical.ReadFeed(answer.Body)
	if err != nil {
		return SubscriptionPreview{}, &SubscriptionError{Failure: readFailure(err)}
	}
	return SubscriptionPreview{Name: split.Name, Events: len(split.Objects)}, nil
}

// run is one fetch and what it keeps; the failure, "" when it went through.
func (s *Subscriptions) run(ctx context.Context, cal model.CalendarID, key string, at time.Time) model.SubscriptionFailure {
	address, ok := s.address(key)
	if !ok {
		return model.FailureNoAddress
	}
	zone := s.cfg.Zone()
	window := Window(at, zone)
	start := Day(window.From, zone)
	listed, err := s.cfg.Store.WindowListedFrom(ctx, cal)
	if err != nil {
		return model.FailureServer
	}
	moved := listed != start
	last, err := s.cfg.Store.SubscriptionValidators(ctx, cal)
	if err != nil {
		return model.FailureServer
	}
	etag, modified := last.ETag, last.LastModified
	if moved {
		etag, modified = "", ""
	}
	answer, err := dav.FeedClient{HTTP: s.cfg.HTTP}.Fetch(ctx, address, etag, modified)
	if err != nil {
		return feedFailure(err)
	}
	if answer.Unchanged {
		return failureOf(s.cfg.Store.SetSubscriptionFetched(ctx, cal, at, last))
	}
	sum := sha256.Sum256(answer.Body)
	validators := store.SubscriptionValidators{ETag: answer.ETag, LastModified: answer.LastModified, BodyHash: hex.EncodeToString(sum[:])}
	if !moved && validators.BodyHash == last.BodyHash {
		return failureOf(s.cfg.Store.SetSubscriptionFetched(ctx, cal, at, validators))
	}
	split, err := ical.ReadFeed(answer.Body)
	if err != nil {
		return readFailure(err)
	}
	if f := s.keep(ctx, split, cal, window, moved); f != "" {
		return f
	}
	if err := s.cfg.Store.SetWindowListedFrom(ctx, cal, start); err != nil {
		return model.FailureServer
	}
	return failureOf(s.cfg.Store.SetSubscriptionFetched(ctx, cal, at, validators))
}

// address is the subscription's address from the secret store.
func (s *Subscriptions) address(key string) (*url.URL, bool) {
	if s.cfg.Secrets == nil {
		return nil, false
	}
	text, ok, err := s.cfg.Secrets.Get(SubscriptionKey(key))
	if err != nil || !ok {
		return nil, false
	}
	return dav.FeedAddress(text.Reveal())
}

// keep keeps the objects that changed (all of them when the window moved), refuses the unreadable,
// and drops what the file no longer has.
func (s *Subscriptions) keep(ctx context.Context, split ical.FeedSplit, cal model.CalendarID, w store.Window, moved bool) model.SubscriptionFailure {
	held, err := s.cfg.Store.RemoteEventETags(ctx, cal)
	if err != nil {
		return model.FailureServer
	}
	skipped, err := s.cfg.Store.SkippedEvents(ctx, cal)
	if err != nil {
		return model.FailureServer
	}
	for href, skip := range skipped {
		held[href] = skip.ETag
	}
	present := map[string]bool{}
	for _, object := range split.Objects {
		present[object.Href] = true
		if !moved && held[object.Href] == object.ETag {
			continue
		}
		if ctx.Err() != nil {
			return model.FailureServer
		}
		if keep(ctx, s.cfg.Store, object.Href, object.ETag, object.Data, "", cal, w) != nil {
			return model.FailureServer
		}
	}
	for _, object := range split.Refused {
		present[object.Href] = true
		if held[object.Href] == object.ETag {
			continue
		}
		if s.cfg.Store.SetSkippedEvent(ctx, cal, object.Href, object.ETag, true) != nil {
			return model.FailureServer
		}
	}
	var gone []string
	for href := range held {
		if !present[href] {
			gone = append(gone, href)
		}
	}
	if len(gone) > 0 {
		if s.cfg.Store.RemoveRemoteEvents(ctx, cal, gone) != nil || s.cfg.Store.RemoveSkippedEvents(ctx, cal, gone) != nil {
			return model.FailureServer
		}
	}
	return ""
}

// feedFailure is a fetch's failure as the owner is told it.
func feedFailure(err error) model.SubscriptionFailure {
	switch {
	case errors.Is(err, dav.ErrNet), errors.Is(err, dav.ErrCertificate), errors.Is(err, dav.ErrUnknownHost):
		return model.FailureUnreachable
	case errors.Is(err, dav.ErrUnauthorized):
		return model.FailureUnshared
	case errors.Is(err, dav.ErrNotFound):
		return model.FailureUnpublished
	case errors.Is(err, dav.ErrTooLarge):
		return model.FailureTooLarge
	}
	return model.FailureServer
}

// readFailure is a body that does not read as a calendar.
func readFailure(err error) model.SubscriptionFailure {
	if errors.Is(err, ical.ErrTooLarge) {
		return model.FailureTooLarge
	}
	return model.FailureNotCalendar
}

// failureOf is a store call's failure: the server's problem as far as the owner can tell.
func failureOf(err error) model.SubscriptionFailure {
	if err != nil {
		return model.FailureServer
	}
	return ""
}
