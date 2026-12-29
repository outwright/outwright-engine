// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/syncerr"
	"github.com/outwright/outwright-engine/store"
)

// ctagPrefix starts a sync token slot holding a ctag (for a calendar without sync-collection).
const ctagPrefix = "ctag:"

// Window is the span of time the store holds events for: a year back to two years ahead of the
// start of today in zone.
func Window(now time.Time, zone *time.Location) store.Window {
	if zone == nil {
		zone = time.Local
	}
	y, m, d := now.In(zone).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, zone)
	from, to := today.AddDate(-1, 0, 0), today.AddDate(2, 0, 0)
	if to.Before(from) {
		to = from
	}
	return store.Window{From: from, To: to, Zone: zone}
}

// Day is yyyymmdd of an instant in zone.
func Day(t time.Time, zone *time.Location) int {
	y, m, d := t.In(zone).Date()
	return y*10_000 + int(m)*100 + d
}

// Config is what a Syncer works with.
type Config struct {
	Account  model.Account
	Store    *store.Store
	Accounts *accounts.Service
	// Lock is the account's turn, shared with its mail; nil gives the syncer one of its own.
	Lock *accounts.Lock
	// HTTP is the client DAV goes over; nil is dav's own.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Zone is the zone the owner's calendar is laid out in; nil is time.Local.
	Zone func() *time.Location
	// Wording is the words of the mails about meetings, in the owner's language; nil is English.
	Wording *MeetingWording
	// Log is where the intake says why an invitation was not taken; nil logs nowhere.
	Log *slog.Logger
	// Refused is told each queued change the server refused that is given up, with the server's
	// refusal (a *SyncError over the DAV adapter's error); nil tells no one.
	Refused func(err error)
}

// Syncer keeps one account's calendars in step with its CalDAV server: the owner's queued changes
// first, then the calendar list, then every calendar's events: a time-range listing of the window
// when the window has moved, else sync-collection (or the listing again where the server has
// none, by ctag and ETags). Each step runs under the account's lock, between the mail operations.
type Syncer struct {
	account   model.Account
	store     *store.Store
	accounts  *accounts.Service
	lock      *accounts.Lock
	http      *http.Client
	now       func() time.Time
	zone      func() *time.Location
	wording   MeetingWording
	log       *slog.Logger
	onRefused func(err error)

	mu      sync.Mutex
	retired bool
}

// NewSyncer is a syncer for c.Account.
func NewSyncer(c Config) *Syncer {
	s := &Syncer{account: c.Account, store: c.Store, accounts: c.Accounts, lock: c.Lock, http: c.HTTP, now: c.Now, zone: c.Zone,
		onRefused: c.Refused}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.zone == nil {
		s.zone = func() *time.Location { return time.Local }
	}
	s.wording = EnglishWording
	if c.Wording != nil {
		s.wording = *c.Wording
	}
	s.log = c.Log
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

// Account is the account the syncer was made for.
func (s *Syncer) Account() model.Account { return s.account }

// Retire stops the syncer: replaced by another for the account, it does nothing more.
func (s *Syncer) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}

// Sync sends the queued changes, then brings every calendar in step (also when the server failed
// a change). A calendar that fails is skipped and its error returned once the others are done;
// a connection or sign-in failure stops at once. An account without a CalDAV address, or with
// its calendar turned off, syncs nothing.
func (s *Syncer) Sync(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	var first error
	var calendars []pairedCalendar
	err = s.exclusive(ctx, func(ctx context.Context) error {
		if err := s.runQueue(ctx, client); err != nil {
			if !isServerTrouble(err) {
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
		if stopsTheRound(err) {
			break
		}
	}
	return first
}

// RunChanges sends the queued changes only.
func (s *Syncer) RunChanges(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	return s.exclusive(ctx, func(ctx context.Context) error { return s.runQueue(ctx, client) })
}

// client is a CalDAV client for the account's address; false when it has none or the owner
// turned the calendar off. The credential goes only to accounts.DAVHosts.
func (s *Syncer) client(ctx context.Context) (*dav.CalDAV, bool, error) {
	a := s.account
	if a.CalDAVOff || a.CalDAV == "" || a.CalendarVia == model.CalendarViaGraph {
		return nil, false, nil
	}
	at, err := url.Parse(a.CalDAV)
	if err != nil || at.Hostname() == "" {
		return nil, false, nil
	}
	if s.accounts == nil {
		return nil, false, &SyncError{Kind: KindNoPassword}
	}
	c, err := s.accounts.Credentials(ctx, a)
	if err != nil {
		return nil, false, credentialErr(err)
	}
	client := dav.Client{HTTP: s.http, User: a.User, Password: c.Password, Token: c.AccessToken, Hosts: accounts.DAVHosts(at, a),
		Renew: s.accounts.Renewal(a), Account: string(a.ID)}
	return dav.NewCalDAV(client, at), true, nil
}

// exclusive runs body with no other operation of this account in between.
func (s *Syncer) exclusive(ctx context.Context, body func(context.Context) error) error {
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

// span is the window events are held for now, in the zone they are laid out in.
func (s *Syncer) span() store.Window { return Window(s.now(), s.zone()) }

// syncCalendar brings one calendar's events in step.
func (s *Syncer) syncCalendar(ctx context.Context, remote dav.Calendar, local model.CalendarID, client *dav.CalDAV) error {
	window := s.span()
	start := Day(window.From, window.Zone)
	token, err := s.store.CalendarSyncToken(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	listedFrom, err := s.store.WindowListedFrom(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	var h held
	if h.known, err = s.store.RemoteEventETags(ctx, local); err != nil {
		return storeErr(err)
	}
	if h.skipped, err = s.store.SkippedEvents(ctx, local); err != nil {
		return storeErr(err)
	}
	ctag := ""
	if remote.CTag != "" {
		ctag = ctagPrefix + remote.CTag
	}
	usesTokens := remote.OffersSyncCollection && !strings.HasPrefix(token, ctagPrefix)
	var d diff
	switch {
	case listedFrom != start:
		if d, err = s.listing(ctx, remote, window, h, true, client); err != nil {
			return err
		}
	case usesTokens && token != "":
		if token == remote.SyncToken {
			return nil
		}
		changes, err := client.Changes(ctx, remote.Href, token)
		switch {
		case errors.Is(err, dav.ErrTokenInvalid):
			if d, err = s.listing(ctx, remote, window, h, false, client); err != nil {
				return err
			}
		case err != nil:
			return davErr(err)
		default:
			d = h.changed(changes)
		}
	default:
		if ctag != "" && ctag == token {
			return nil
		}
		if d, err = s.listing(ctx, remote, window, h, false, client); err != nil {
			return err
		}
	}
	if d.token == "" {
		if remote.OffersSyncCollection {
			d.token = remote.SyncToken
		} else {
			d.token = ctag
		}
	}
	if err := s.apply(ctx, d, remote, local, window, client); err != nil {
		return err
	}
	return storeErr(s.store.SetWindowListedFrom(ctx, local, start))
}

// listing is the server's time-range listing of the window, against what is held.
func (s *Syncer) listing(ctx context.Context, remote dav.Calendar, w store.Window, h held, moved bool, client *dav.CalDAV) (diff, error) {
	server, err := client.ETags(ctx, remote.Href, w.From, w.To)
	if err != nil {
		return diff{}, davErr(err)
	}
	return h.listed(server, moved), nil
}

// apply fetches the changed objects and stores them, drops the removed ones, then keeps the
// token. An object the server did not hand over (gone meanwhile, past the size cap) is not
// removed; one past the cap is remembered as refused.
func (s *Syncer) apply(ctx context.Context, d diff, remote dav.Calendar, local model.CalendarID, w store.Window, client *dav.CalDAV) error {
	var fetched dav.Fetched
	if len(d.fetch) > 0 {
		var err error
		if fetched, err = client.Fetch(ctx, remote.Href, d.fetch); err != nil {
			return davErr(err)
		}
	}
	for _, object := range fetched.Found {
		if err := keep(ctx, s.store, object.Href.String(), object.ETag, object.Data, object.ScheduleTag, local, w); err != nil {
			return err
		}
	}
	for _, href := range fetched.Oversized {
		key := href.String()
		if err := s.store.SetSkippedEvent(ctx, local, key, d.etags[key], true); err != nil {
			return storeErr(err)
		}
	}
	if len(d.removed) > 0 {
		if err := s.store.RemoveRemoteEvents(ctx, local, d.removed); err != nil {
			return storeErr(err)
		}
	}
	if err := s.store.RemoveSkippedEvents(ctx, local, d.forgotten); err != nil {
		return storeErr(err)
	}
	return storeErr(s.store.SetCalendarSyncToken(ctx, local, d.token))
}

// diff is what a calendar's sync found: the objects to fetch and the ETag each was listed with,
// the hrefs gone, the skipped hrefs to forget, the token to keep.
type diff struct {
	fetch     []*url.URL
	etags     map[string]string
	removed   []string
	forgotten []string
	token     string
}

// held is a calendar's objects held as events, and those the server has that are not kept, by
// href.
type held struct {
	known   map[string]string
	skipped map[string]store.SkippedEvent
}

// listed is what differs from a listing of the window. An object skipped before is fetched again
// only when its ETag changed, or (when it had no occurrence in the window) when the window moved.
func (h held) listed(server map[string]string, moved bool) diff {
	d := diff{etags: map[string]string{}}
	for key, etag := range server {
		if h.known[key] == etag {
			continue
		}
		if skip, ok := h.skipped[key]; ok && skip.ETag == etag && (!moved || skip.Refused) {
			continue
		}
		u, err := url.Parse(key)
		if err != nil {
			continue
		}
		d.fetch = append(d.fetch, u)
		d.etags[key] = etag
	}
	for key := range h.known {
		if _, ok := server[key]; !ok {
			d.removed = append(d.removed, key)
		}
	}
	for key := range h.skipped {
		if _, ok := server[key]; !ok {
			d.forgotten = append(d.forgotten, key)
		}
	}
	return d
}

// changed is what sync-collection reported: the changed objects not held at that ETag already.
func (h held) changed(c dav.Changes) diff {
	d := diff{etags: map[string]string{}, token: c.Token}
	for _, change := range c.Changed {
		key := change.Href.String()
		skip, skipped := h.skipped[key]
		if change.ETag == "" || (h.known[key] != change.ETag && (!skipped || skip.ETag != change.ETag)) {
			d.fetch = append(d.fetch, change.Href)
			d.etags[key] = change.ETag
		}
	}
	for _, href := range c.Removed {
		d.removed = append(d.removed, href.String())
	}
	d.forgotten = d.removed
	return d
}

// ErrorKind is which part of a sync failed (syncerr.Kind).
type ErrorKind = syncerr.Kind

// The kinds of failure.
const (
	KindDAV         = syncerr.KindDAV
	KindStore       = syncerr.KindStore
	KindNoPassword  = syncerr.KindNoPassword
	KindNeedsSignIn = syncerr.KindNeedsSignIn
	KindSecrets     = syncerr.KindSecrets
	KindCancelled   = syncerr.KindCancelled
	KindGraph       = syncerr.KindGraph
)

// syncOf names this service's failures.
type syncOf struct{}

func (syncOf) SyncOf() string { return "calendar" }

// SyncError is why a calendar sync or a queued change failed (syncerr.Error).
type SyncError = syncerr.Error[syncOf]

var (
	davErr          = syncerr.DAV[syncOf]
	storeErr        = syncerr.Store[syncOf]
	credentialErr   = syncerr.Credential[syncOf]
	graphErr        = syncerr.Graph[syncOf]
	davKind         = syncerr.DAVKind[syncOf]
	graphKind       = syncerr.GraphKind[syncOf]
	stopsTheRound   = syncerr.StopsTheRound[syncOf]
	isServerTrouble = syncerr.IsServerTrouble[syncOf]
	isGraphTrouble  = syncerr.IsGraphTrouble[syncOf]
	isPassing       = syncerr.IsPassing[syncOf]
	tryGap          = syncerr.TryGap[syncOf]
	failureCode     = syncerr.CodeOf[syncOf]
)
