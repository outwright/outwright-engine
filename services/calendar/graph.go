// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// GraphConfig is what a GraphSyncer works with.
type GraphConfig struct {
	Account  model.Account
	Store    *store.Store
	Accounts *accounts.Service
	// Base is where the account's provider has its Graph ("https://…/v1.0/"); "" syncs nothing.
	Base string
	// Lock is the account's turn, shared with its mail; nil gives the syncer one of its own.
	Lock *accounts.Lock
	// HTTP is the client Graph goes over; nil is graph's own.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Zone is the zone the owner's calendar is laid out in; nil is time.Local.
	Zone func() *time.Location
}

// graphRequestsAtOnce is Graph's limit of requests at once per mailbox.
const graphRequestsAtOnce = 4

// GraphSyncer keeps a Graph account's calendars in step with Graph, as Syncer does for CalDAV
// (GraphCalendarSyncer.swift): the owner's queued changes first, then the calendar list, then
// every calendar. Each sync lists the window's calendarView and asks for the series masters'
// change keys; an event is fetched again only when its version moved. A single event's version is
// its change key; a series' is its change key with its exceptions' ids and change keys in the
// window and a digest of its occurrences' ids, so a moved or cancelled occurrence refetches it. An
// event's href is "me/events/<id>"; its held server copy is its JSON as Graph sent it. Each step
// runs under the account's lock.
type GraphSyncer struct {
	cfg  GraphConfig
	lock *accounts.Lock

	mu      sync.Mutex
	retired bool
}

// NewGraphSyncer is a syncer for c.Account.
func NewGraphSyncer(c GraphConfig) *GraphSyncer {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Zone == nil {
		c.Zone = func() *time.Location { return time.Local }
	}
	s := &GraphSyncer{cfg: c, lock: c.Lock}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	return s
}

// Account is the account the syncer was made for.
func (s *GraphSyncer) Account() model.Account { return s.cfg.Account }

// Retire stops the syncer: replaced by another for the account, it does nothing more.
func (s *GraphSyncer) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}

// Sync sends the queued changes, then brings every calendar in step (also when Graph failed a
// change). A calendar that fails is skipped and its error returned once the others are done;
// anything but Graph's own trouble stops at once.
func (s *GraphSyncer) Sync(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	var first error
	var calendars []graphCalendar
	err = s.exclusive(ctx, func(ctx context.Context) error {
		if err := s.runQueue(ctx, client); err != nil {
			if !isGraphTrouble(err) {
				return err
			}
			first = err
		}
		var err error
		calendars, err = s.listCalendars(ctx, client)
		return err
	})
	if err != nil {
		return err
	}
	for _, c := range calendars {
		err := s.exclusive(ctx, func(ctx context.Context) error { return s.syncCalendar(ctx, c.remote, c.local, client) })
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if !isGraphTrouble(err) {
			break
		}
	}
	return first
}

// RunChanges sends the queued changes only.
func (s *GraphSyncer) RunChanges(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	return s.exclusive(ctx, func(ctx context.Context) error { return s.runQueue(ctx, client) })
}

// client is a Graph client on the account's token; false for an account whose calendars are not
// over Graph. The token is asked for first, so a refused sign-in is said as such.
func (s *GraphSyncer) client(ctx context.Context) (*graph.Client, bool, error) {
	a := s.cfg.Account
	if a.CalendarVia != model.CalendarViaGraph || s.cfg.Base == "" {
		return nil, false, nil
	}
	c, err := accounts.GraphClient(ctx, s.cfg.Accounts, a, s.cfg.Base, s.cfg.HTTP)
	if err != nil {
		return nil, false, graphErr(err)
	}
	return c, true, nil
}

// exclusive runs body with no other operation of this account in between.
func (s *GraphSyncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.TurnOf(ctx)
	if err := s.lock.Acquire(ctx); err != nil {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	defer s.lock.Release()
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return &SyncError{Kind: KindCancelled}
	}
	return body(ctx)
}

type graphCalendar struct {
	remote graph.Calendar
	local  model.CalendarID
}

// listCalendars stores Graph's calendars (its default one first), paired with their ids here.
func (s *GraphSyncer) listCalendars(ctx context.Context, client *graph.Client) ([]graphCalendar, error) {
	remote, err := client.Calendars(ctx)
	if err != nil {
		return nil, graphErr(err)
	}
	slices.SortStableFunc(remote, func(a, b graph.Calendar) int {
		switch {
		case a.IsDefault == b.IsDefault:
			return 0
		case a.IsDefault:
			return -1
		}
		return 1
	})
	listed := make([]store.CalendarListing, 0, len(remote))
	for _, c := range remote {
		l := store.CalendarListing{Href: c.Path(), Name: c.Name, IsReadOnly: !c.CanEdit}
		if c.HasColor {
			color := c.Color
			l.Color = &color
		}
		listed = append(listed, l)
	}
	if err := s.cfg.Store.ReplaceCalendars(ctx, s.cfg.Account.ID, listed); err != nil {
		return nil, storeErr(err)
	}
	local, err := s.cfg.Store.Calendars(ctx, s.cfg.Account.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	ids := map[string]model.CalendarID{}
	for _, c := range local {
		if _, ok := ids[c.Href]; !ok {
			ids[c.Href] = c.ID
		}
	}
	var out []graphCalendar
	for _, c := range remote {
		if id, ok := ids[c.Path()]; ok {
			out = append(out, graphCalendar{remote: c, local: id})
		}
	}
	return out, nil
}

// graphVersion is what one event in the window is now.
type graphVersion struct {
	id       string
	isSeries bool
	tag      string
}

// syncCalendar stores the calendar's new and changed events in the window and drops the ones gone
// from it.
func (s *GraphSyncer) syncCalendar(ctx context.Context, remote graph.Calendar, local model.CalendarID, client *graph.Client) error {
	w := Window(s.cfg.Now(), s.cfg.Zone())
	versions, err := s.versions(ctx, remote, w, client)
	if err != nil {
		return err
	}
	held, err := s.cfg.Store.RemoteEventETags(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	skipped, err := s.cfg.Store.SkippedEvents(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	hrefs := make([]string, 0, len(versions))
	for href := range versions {
		hrefs = append(hrefs, href)
	}
	slices.Sort(hrefs)
	for _, href := range hrefs {
		v := versions[href]
		if tag, ok := held[href]; ok && tag == v.tag {
			continue
		}
		if skip, ok := skipped[href]; ok && skip.ETag == v.tag {
			continue
		}
		fetched, ok, err := s.fetch(ctx, v.id, v.isSeries, client)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := s.keep(ctx, href, v.tag, fetched.Data, local, w); err != nil {
			return err
		}
	}
	var removed, forgotten []string
	for href := range held {
		if _, ok := versions[href]; !ok {
			removed = append(removed, href)
		}
	}
	for href := range skipped {
		if _, ok := versions[href]; !ok {
			forgotten = append(forgotten, href)
		}
	}
	if len(removed) > 0 {
		if err := s.cfg.Store.RemoveRemoteEvents(ctx, local, removed); err != nil {
			return storeErr(err)
		}
	}
	return storeErr(s.cfg.Store.RemoveSkippedEvents(ctx, local, forgotten))
}

// keep stores one event as Graph has it. One that cannot be read is remembered as refused; one
// with no occurrence in the window as laid out here, as skipped (not fetched until it changes).
func (s *GraphSyncer) keep(ctx context.Context, href, tag string, data []byte, local model.CalendarID, w store.Window) error {
	st := s.cfg.Store
	series, ok := GraphSeries(data, s.cfg.Account.OwnEmails())
	if !ok {
		return storeErr(st.SetSkippedEvent(ctx, local, href, tag, true))
	}
	if len(model.Occurrences(series, w.From, w.To, w.Zone)) == 0 {
		if err := st.RemoveRemoteEvents(ctx, local, []string{href}); err != nil {
			return storeErr(err)
		}
		return storeErr(st.SetSkippedEvent(ctx, local, href, tag, false))
	}
	if _, err := st.UpsertRemoteEvent(ctx, store.RemoteEvent{Calendar: local, Href: href, ETag: tag, ICS: data, Series: series}, w); err != nil {
		return storeErr(err)
	}
	return storeErr(st.RemoveSkippedEvents(ctx, local, []string{href}))
}

// versions is the version of every single event and series with an occurrence in the window, by
// href.
func (s *GraphSyncer) versions(ctx context.Context, remote graph.Calendar, w store.Window, client *graph.Client) (map[string]graphVersion, error) {
	view, err := client.CalendarView(ctx, remote, w.From, w.To)
	if err != nil {
		return nil, graphErr(err)
	}
	found := map[string]graphVersion{}
	exceptions := map[string][]string{}
	occurrences := map[string][]string{}
	var order []string
	for _, stub := range view {
		if stub.SeriesID == "" {
			found[graphEventHref(stub.ID)] = graphVersion{id: stub.ID, tag: stub.ChangeKey}
			continue
		}
		if _, ok := occurrences[stub.SeriesID]; !ok {
			order = append(order, stub.SeriesID)
		}
		occurrences[stub.SeriesID] = append(occurrences[stub.SeriesID], stub.ID)
		if stub.Type == "exception" {
			exceptions[stub.SeriesID] = append(exceptions[stub.SeriesID], stub.ID+":"+stub.ChangeKey)
		}
	}
	// A series' own change key is asked for alone; with its exceptions' keys and (hashed) the ids of
	// its occurrences in the window, so a cancelled occurrence moves its version too.
	keys, err := s.changeKeys(ctx, order, client)
	if err != nil {
		return nil, err
	}
	for _, id := range order {
		key, ok := keys[id]
		if !ok {
			continue
		}
		ex := slices.Sorted(slices.Values(exceptions[id]))
		parts := append(append([]string{key}, ex...), graphDigest(slices.Sorted(slices.Values(occurrences[id]))))
		found[graphEventHref(id)] = graphVersion{id: id, isSeries: true, tag: strings.Join(parts, "|")}
	}
	return found, nil
}

// changeKeys is the change key of each series Graph still has, asked for graphRequestsAtOnce at
// a time.
func (s *GraphSyncer) changeKeys(ctx context.Context, ids []string, client *graph.Client) (map[string]string, error) {
	type answer struct {
		key   string
		found bool
		err   error
	}
	answers := make([]answer, len(ids))
	var wg sync.WaitGroup
	slots := make(chan struct{}, graphRequestsAtOnce)
	for i, id := range ids {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			key, found, err := client.ChangeKey(ctx, id)
			answers[i] = answer{key, found, err}
		}()
	}
	wg.Wait()
	keys := map[string]string{}
	for i, a := range answers {
		if a.err != nil {
			return nil, graphErr(a.err)
		}
		if a.found {
			keys[ids[i]] = a.key
		}
	}
	return keys, nil
}

// fetch is the event (or the series with its exceptions) with id; false when Graph has none.
func (s *GraphSyncer) fetch(ctx context.Context, id string, isSeries bool, client *graph.Client) (graph.EventData, bool, error) {
	var e graph.EventData
	var ok bool
	var err error
	if isSeries {
		e, ok, err = client.Series(ctx, id)
	} else {
		e, ok, err = client.Event(ctx, id)
	}
	return e, ok, graphErr(err)
}

// graphDigest is FNV-1a 64 of the ids, in hex: a short stand-in for a long list.
func graphDigest(ids []string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.Join(ids, "\n")))
	return strconv.FormatUint(h.Sum64(), 16)
}

func graphEventHref(id string) string { return "me/events/" + id }

// graphEventID is the Graph id of a held event's href ("me/events/<id>").
func graphEventID(href string) (string, bool) {
	id, ok := strings.CutPrefix(href, "me/events/")
	return id, ok && id != ""
}

// MARK: Failures

// graphRefusedForGood is a refusal no retry changes: 404, 403, 409, or a 4xx other than 408, 423
// and 429.
func graphRefusedForGood(err error) bool {
	var ge *graph.Error
	if !errors.As(err, &ge) {
		return false
	}
	switch ge.Kind {
	case graph.KindNotFound, graph.KindForbidden, graph.KindConflict:
		return true
	case graph.KindStatus:
		return refusedForGood(ge.Status)
	}
	return false
}
