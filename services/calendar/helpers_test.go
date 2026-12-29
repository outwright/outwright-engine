// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// syncNow is the tests' clock: the Swift tests' fixedNow.
var syncNow = time.Unix(1_793_966_400, 0).UTC()

// syncZone is the zone the tests' calendar is laid out in.
var syncZone = func() *time.Location {
	z, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		return time.UTC
	}
	return z
}()

// clock is a clock the test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(days int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.AddDate(0, 0, days)
}

// eventText is a synthetic calendar object with one event, an hour long, starting hours after
// the tests' clock.
func eventText(uid, title string, hours float64, rule string, extra ...string) string {
	start := syncNow.Add(time.Duration(hours * float64(time.Hour)))
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:" + title}
	if rule != "" {
		lines = append(lines, "RRULE:"+rule)
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return icsText(lines)
}

func alarm(trigger string) []string {
	return []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:" + trigger, "END:VALARM"}
}

// calHarness is a fake CalDAV server and a store with an account pointed at it.
type calHarness struct {
	t       *testing.T
	ctx     context.Context
	server  *davserver.CalDAV
	store   *store.Store
	service *accounts.Service
	account model.Account
	clock   *clock
}

func withCalendars(t *testing.T, syncCollection, calDAV bool) *calHarness {
	t.Helper()
	server := davserver.StartCalDAV(t, davserver.Options{NoSyncCollection: !syncCollection})
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"}
	a := model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)
	a.DisplayName = "Göran"
	if calDAV {
		a.CalDAV = server.URL("/").String()
	}
	h := &calHarness{t: t, ctx: context.Background(), server: server, store: st, account: a, clock: &clock{now: syncNow},
		service: &accounts.Service{Store: st, Secrets: &fake.Secrets{}, Providers: accounts.NewRegistry(accounts.Standard{})}}
	h.must(st.SaveAccount(h.ctx, a))
	h.must(h.service.Secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("secret")))
	return h
}

func (h *calHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *calHarness) syncer() *Syncer {
	return NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }})
}

// occurrences is every occurrence held, in the store's window.
func (h *calHarness) occurrences() []model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, syncNow.AddDate(0, 0, -400), syncNow.AddDate(0, 0, 800), nil)
	h.must(err)
	return all
}

// heldTitles are the titles of the events held, sorted, one per event.
func (h *calHarness) heldTitles() []string {
	h.t.Helper()
	seen := map[model.EventID]bool{}
	var out []string
	for _, o := range h.occurrences() {
		if !seen[o.ID] {
			seen[o.ID] = true
			out = append(out, o.Occurrence.Details.Title)
		}
	}
	slices.Sort(out)
	return out
}

func (h *calHarness) event(title string) model.CalendarEvent {
	h.t.Helper()
	for _, o := range h.occurrences() {
		if o.Occurrence.Details.Title == title {
			return o
		}
	}
	h.t.Fatalf("no event %q in %v", title, h.heldTitles())
	return model.CalendarEvent{}
}

func (h *calHarness) eventByID(id model.EventID) model.CalendarEvent {
	h.t.Helper()
	e, ok, err := h.store.Event(h.ctx, id, nil)
	h.must(err)
	if !ok {
		h.t.Fatalf("no event %v", id)
	}
	return e
}

func (h *calHarness) calendar(name string) model.CalendarInfo {
	h.t.Helper()
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range all {
		if c.Name == name {
			return c
		}
	}
	h.t.Fatalf("no calendar %q", name)
	return model.CalendarInfo{}
}

func (h *calHarness) pending() int {
	h.t.Helper()
	n, err := h.store.PendingEventChangeCount(h.ctx, h.account.ID)
	h.must(err)
	return n
}

// serverSeries are the fake's objects of a calendar, read.
func (h *calHarness) serverSeries(cal *url.URL) []model.EventSeries {
	h.t.Helper()
	var found []model.EventSeries
	for _, text := range h.server.Events(cal) {
		c, err := ical.Read([]byte(text))
		h.must(err)
		found = append(found, Series(c)...)
	}
	return found
}

func (h *calHarness) sync(s *Syncer) {
	h.t.Helper()
	h.must(s.Sync(h.ctx))
}

func (h *calHarness) runChanges(s *Syncer) {
	h.t.Helper()
	h.must(s.RunChanges(h.ctx))
}

func (h *calHarness) multigets() int { return len(h.server.Multigets()) }

// titlesIn are the titles of the events held in the calendar named name, sorted, one per event.
func (h *calHarness) titlesIn(name string) []string {
	h.t.Helper()
	id := h.calendar(name).ID
	seen := map[model.EventID]bool{}
	var out []string
	for _, o := range h.occurrences() {
		if o.CalendarID == id && !seen[o.ID] {
			seen[o.ID] = true
			out = append(out, o.Occurrence.Details.Title)
		}
	}
	slices.Sort(out)
	return out
}

// pass moves the clock on by d.
func (c *clock) pass(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// refusingWrites answers every PUT and DELETE with its status while one is set, only those whose
// path holds only when that is set; anything else goes to the server.
type refusingWrites struct {
	next   http.RoundTripper
	status atomic.Int64
	only   string
}

func (w *refusingWrites) RoundTrip(r *http.Request) (*http.Response, error) {
	status := int(w.status.Load())
	if status == 0 || (r.Method != http.MethodPut && r.Method != http.MethodDelete) ||
		(w.only != "" && !strings.Contains(r.URL.Path, w.only)) {
		return w.next.RoundTrip(r)
	}
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return &http.Response{StatusCode: status, Status: fmt.Sprint(status), Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")),
		Request: r}, nil
}

const davTokenProvider model.ProviderID = "example-oauth"

type davTokens struct{ tokens *accounts.Tokens }

func (p davTokens) ID() model.ProviderID         { return davTokenProvider }
func (p davTokens) Tokens() accounts.TokenSource { return p.tokens }

// withTokens makes the harness's account one signed in with tokens from a fake token endpoint, its
// sign-in's access token held and taken by the CalDAV server.
func (h *calHarness) withTokens() *oauthserver.Server {
	h.t.Helper()
	s := oauthserver.Start(h.t, oauthserver.Config{})
	client := oauth.Client{Authorize: s.Authorize, Token: s.Token, ClientID: s.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access", "https://dav.example.org/all"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(h.ctx, s.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	h.must(err)
	h.must(h.service.Secrets.Remove(accounts.PasswordKey(h.account.ID)))
	h.must(accounts.KeepSignIn(h.service.Secrets, h.account, signIn))
	tokens := &accounts.Tokens{Secrets: h.service.Secrets,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.service.Providers.Register(davTokens{tokens: tokens})
	h.account.Auth, h.account.Provider = model.AuthOAuth, davTokenProvider
	h.must(h.store.SaveAccount(h.ctx, h.account))
	tokens.Hold(h.account.ID, accounts.ResourceMail, signIn)
	h.server.AcceptToken(signIn.Access.Reveal())
	return s
}

func lunch() model.EventDetails {
	return model.EventDetails{Title: "Lunch", Start: model.UTCTime(syncNow), End: model.UTCTime(syncNow.Add(time.Hour))}
}

// mappingSeeds are FuzzMapping's seeds, run as unit cases by TestMappingSeeds.
func mappingSeeds(_ testing.TB, add func(data []byte)) {
	for _, lines := range [][]string{weekly, ranged, twoRanges, invitation,
		conferenceCalendar([]string{"CONFERENCE;VALUE=URI;FEATURE=PHONE:tel:+1", "CONFERENCE;VALUE=URI;FEATURE=AUDIO,VIDEO:https://meet.example.org/v",
			"X-GOOGLE-CONFERENCE:https://meet.example.org/g"}, []string{"X-MICROSOFT-SKYPETEAMSMEETINGURL:https://teams.example.org/t"})} {
		add([]byte(icsText(lines)))
	}
	add([]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTART:20261109T090000Z\r\nDURATION:-P99999999W\r\nRDATE;VALUE=PERIOD:20261109T090000Z/PT1H,\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
}

func TestMappingSeeds(t *testing.T) {
	mappingSeeds(t, func(data []byte) { checkMapping(t, data) })
}

func checkMapping(t *testing.T, data []byte) {
	c, err := ical.Read(data)
	if err != nil {
		return
	}
	for _, s := range Series(c) {
		at := model.DateOnly(2026, 11, 16)
		if len(s.Overrides) > 0 {
			at = s.Overrides[0].RecurrenceID
		}
		details := model.EventDetails{Title: "t", Start: at, End: at}
		if s.Base != nil {
			details = *s.Base
			if link, ok := model.JoinLink(details.JoinURL); details.JoinURL != "" && (!ok || link != details.JoinURL) {
				t.Errorf("join link kept unchecked: %q", details.JoinURL)
			}
		}
		five := 5
		for _, edit := range []model.EventEdit{
			update(details, s.Rule, nil), update(details, nil, &at), deleting(&at), deleting(nil),
			{Kind: model.EditRespond, Response: model.ResponseAccepted, Scope: model.EditScope{Occurrence: &at}},
			{Kind: model.EditOwnReminder, Reminder: &five, Scope: model.EditScope{Occurrence: &at}},
			{Kind: model.EditGuestAnswer, Email: "bo@example.org", Response: model.ResponseDeclined},
		} {
			Series(Apply(edit, &c, s.UID, []string{"jk@example.org"}))
		}
	}
}
