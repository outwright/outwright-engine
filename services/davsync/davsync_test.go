// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// The coordinator-level tests of Tests/OutwrightSyncTests/CalendarSyncTests.swift,
// ContactQueueTests.swift, SubscriptionCoordinatorTests.refreshAllRunsSubscriptionsWithoutAccounts,
// InvitationIntakeTests.anInvitationWhoseBodyNeverComes… and DAVDiscoveryTests' "discovery runs
// once per process": the mail coordinator with this package beside it, against the fake servers.

// fixedNow is the Swift tests' clock.
var fixedNow = time.Unix(1_793_966_400, 0).UTC()

func zone(name string) *time.Location {
	z, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return z
}

var stockholm = zone("Europe/Stockholm")

// clock is a clock and a zone the test moves.
type clock struct {
	mu   sync.Mutex
	now  time.Time
	zone *time.Location
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Zone() *time.Location {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.zone
}

func (c *clock) wait(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *clock) advance(days int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.AddDate(0, 0, days)
}

func (c *clock) move(z *time.Location) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zone = z
}

// events records the calendar and contacts broadcasts.
type events struct {
	mu        sync.Mutex
	calendar  []string
	calendars [][]model.CalendarID
	contacts  []string
}

func (e *events) Calendar(account model.AccountID, added, changed, removed []model.EventID, calendars []model.CalendarID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calendar = append(e.calendar, fmt.Sprintf("%s +%d ~%d -%d", account, len(added), len(changed), len(removed)))
	e.calendars = append(e.calendars, calendars)
}

func (e *events) Contacts(account model.AccountID, added, changed, removed []model.ContactID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.contacts = append(e.contacts, fmt.Sprintf("%s +%d ~%d -%d", account, len(added), len(changed), len(removed)))
}

func (e *events) told() ([]string, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calendar), slices.Clone(e.contacts)
}

type harness struct {
	t        *testing.T
	ctx      context.Context
	imap     *imapserver.Server
	caldav   *davserver.CalDAV
	carddav  *davserver.CardDAV
	store    *store.Store
	secrets  *fake.Secrets
	accounts *accounts.Service
	account  model.Account
	clock    *clock
	notifier *fake.Notifier
	events   *events
	locks    *accounts.Locks
	// services is every service made, whose reminders reminders waits for.
	services []*Service
}

type options struct {
	noCalDAV, noCardDAV bool
}

func newHarness(t *testing.T, o ...options) *harness {
	t.Helper()
	var opts options
	if len(o) > 0 {
		opts = o[0]
	}
	h := &harness{t: t, ctx: context.Background(), imap: imapserver.Start(t, imapserver.Options{}),
		caldav: davserver.StartCalDAV(t, davserver.Options{}), carddav: davserver.StartCardDAV(t, davserver.Options{}),
		secrets: &fake.Secrets{}, clock: &clock{now: fixedNow, zone: stockholm}, notifier: &fake.Notifier{}, events: &events{},
		locks: &accounts.Locks{}}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.store = st
	plain := string(lineconn.PlainLoopbackOnly)
	h.account = model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	h.account.DisplayName = "Göran"
	if !opts.noCalDAV {
		h.account.CalDAV = h.caldav.URL("/").String()
	}
	if !opts.noCardDAV {
		h.account.CardDAV = h.carddav.URL("/").String()
	}
	h.must(st.SaveAccount(h.ctx, h.account))
	h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))
	h.accounts = &accounts.Service{Store: st, Secrets: h.secrets, Providers: accounts.NewRegistry(accounts.Standard{}),
		Probe: func(context.Context, *url.URL) (*url.URL, bool, bool) { return nil, false, true }}
	return h
}

func (h *harness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// service is this package over the harness, with the harness's clock, zone and notifier.
func (h *harness) service() *Service {
	s := New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Notifier: h.notifier, Events: h.events,
		Now: h.clock.Now, Zone: h.clock.Zone})
	h.services = append(h.services, s)
	h.t.Cleanup(func() { _ = s.PauseReminders(context.Background()) })
	return s
}

// coordinator is the mail coordinator with s beside it, not started; its long waits are an hour
// unless a test shortens them.
func (h *harness) coordinator(s *Service, shape ...func(*mail.CoordinatorConfig)) *mail.Coordinator {
	cfg := mail.CoordinatorConfig{Store: h.store, Accounts: h.accounts, Locks: h.locks, Companion: s, Now: h.clock.Now,
		ActionDelay: time.Hour, PollInterval: time.Hour, ClockInterval: time.Hour}
	for _, f := range shape {
		f(&cfg)
	}
	c := mail.NewCoordinator(cfg)
	h.t.Cleanup(c.Stop)
	return c
}

func (h *harness) start(c *mail.Coordinator) {
	h.t.Helper()
	run, cancel := context.WithCancel(h.ctx)
	h.must(c.Start(run))
	h.t.Cleanup(func() {
		cancel()
		c.Wait()
	})
}

func utcText(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

// eventText is a calendar object with one event, an hour long, starting hours after the tests'
// clock.
func eventText(uid, title string, hours float64, rule string, extra ...string) string {
	start := fixedNow.Add(time.Duration(hours * float64(time.Hour)))
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:" + title}
	if rule != "" {
		lines = append(lines, "RRULE:"+rule)
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return strings.Join(lines, "\r\n") + "\r\n"
}

func alarm(trigger string) []string {
	return []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:" + trigger, "END:VALARM"}
}

// reminders is the fake notifier's pending reminders: title and when, by when.
func (h *harness) reminders() []string {
	for _, s := range h.services {
		h.must(s.SettleReminders(h.ctx))
	}
	var out []string
	for _, r := range h.notifier.Pending() {
		out = append(out, r.At.UTC().Format(time.RFC3339)+" "+r.Title)
	}
	slices.Sort(out)
	return out
}

func at(hours float64) string {
	return fixedNow.Add(time.Duration(hours * float64(time.Hour))).UTC().Format(time.RFC3339)
}

func (h *harness) occurrences(from, to time.Time) []model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, from, to, nil)
	h.must(err)
	return all
}

func (h *harness) all() []model.CalendarEvent {
	return h.occurrences(fixedNow.AddDate(0, 0, -400), fixedNow.AddDate(0, 0, 800))
}

func (h *harness) calendarNamed(name string) model.CalendarID {
	h.t.Helper()
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range all {
		if c.Name == name {
			return c.ID
		}
	}
	h.t.Fatalf("no calendar %q", name)
	return 0
}

// CalendarSyncTests.remindersFollowServerChanges.
func TestRemindersFollowTheServersChanges(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 2, "", alarm("-PT15M")...), "a", work)
	h.caldav.PutEvent(eventText("b", "No alarm", 3, ""), "b", work)
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	if got := h.reminders(); !slices.Equal(got, []string{at(2-0.25) + " Planning"}) {
		t.Fatalf("first %v", got)
	}
	h.caldav.PutEvent(eventText("a", "Planning", 3, "", alarm("-PT15M")...), "a", work)
	c.RefreshAll(h.ctx)
	if got := h.reminders(); !slices.Equal(got, []string{at(3-0.25) + " Planning"}) {
		t.Fatalf("moved %v", got)
	}
	h.caldav.RemoveEvent("a", work)
	c.RefreshAll(h.ctx)
	if got := h.reminders(); len(got) != 0 {
		t.Fatalf("removed %v", got)
	}
}

// CalendarSyncTests.comingToTheFrontSyncsCalendars, as the daemon has it: started, the coordinator
// syncs the calendars and plans their reminders without being asked.
func TestStartingSyncsTheCalendarsAndPlansTheReminders(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 2, "", alarm("-PT15M")...), "a", work)
	c := h.coordinator(h.service())
	h.start(c)
	wait.Until(t, "reminders", func() bool { return slices.Equal(h.reminders(), []string{at(2-0.25) + " Planning"}) })
}

// floating keeps an event at 09:00 on 2026-11-07 floating (in whatever zone the calendar is laid
// out in), laid out for z.
func (h *harness) floating(z *time.Location) {
	h.must(h.store.ReplaceCalendars(h.ctx, h.account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Work"}}))
	wall := model.CivilTime{Year: 2026, Month: 11, Day: 7, Hour: 9}
	nine := model.EventDetails{Title: "Floating", Start: model.Floating(wall), End: model.Floating(wall)}
	_, err := h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: h.calendarNamed("Work"), Href: "/cal/f.ics", ETag: "1",
		Series: model.EventSeries{UID: "f", Base: &nine}}, calendar.Window(fixedNow, z))
	h.must(err)
}

func (h *harness) floatingStart(z *time.Location) string {
	h.t.Helper()
	all := h.all()
	if len(all) == 0 {
		h.t.Fatal("no event")
	}
	return all[0].Occurrence.Start.In(z).Format("2 15:04")
}

// CalendarSyncTests.phoneZoneChangeLaysEventsOutAgain: the system moved to another zone, and every
// event is laid out again for it.
func TestAZoneChangeLaysTheEventsOutAgain(t *testing.T) {
	h := newHarness(t)
	h.floating(zone("Pacific/Kiritimati"))
	s := h.service()
	s.DayChanged(h.ctx)
	if got := h.floatingStart(stockholm); got != "7 09:00" {
		t.Fatalf("laid out at %s", got)
	}
}

// CalendarSyncTests.zoneChangeNobodyToldOfLaysEventsOutAgain: the clock finds the zone moved on
// the same day, though nobody said.
func TestAZoneChangeNobodyToldOfLaysTheEventsOutAgain(t *testing.T) {
	h := newHarness(t)
	h.floating(stockholm)
	s := h.service()
	s.Tick(h.ctx)
	newYork := zone("America/New_York")
	h.clock.move(newYork)
	s.Tick(h.ctx)
	if got := h.floatingStart(newYork); got != "7 09:00" {
		t.Fatalf("laid out at %s", got)
	}
}

func (h *harness) windowEnd() time.Time { return calendar.Window(h.clock.Now(), h.clock.Zone()).To }

// CalendarSyncTests.newDayLaysEventsOutAgain.
func TestANewDayLaysTheEventsOutAgain(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("d", "Daily", 1, "FREQ=DAILY"), "d", work)
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	end := h.windowEnd()
	if got := h.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 0 {
		t.Fatalf("past the window %d", len(got))
	}
	h.clock.advance(1)
	c.RefreshAll(h.ctx)
	if got := h.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 1 {
		t.Fatalf("the new day %d", len(got))
	}
}

// CalendarSyncTests.dayChangeLaysEventsOutWithoutASync: and the reminders follow.
func TestADayChangeLaysTheEventsOutWithoutASync(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("d", "Daily", 1, "FREQ=DAILY", alarm("-PT15M")...), "d", work)
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	requests := len(h.caldav.Requests())
	end := h.windowEnd()
	h.clock.advance(1)
	s.DayChanged(h.ctx)
	if got := h.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 1 {
		t.Fatalf("the new day %d", len(got))
	}
	if n := len(h.caldav.Requests()); n != requests {
		t.Errorf("%d requests, then %d", requests, n)
	}
	// The day after's occurrence is the one now reminded of first.
	if got := h.reminders(); len(got) == 0 || got[0] != at(24+1-0.25)+" Daily" {
		t.Errorf("reminders %v", got)
	}
}

// CalendarSyncTests.aNewStartOnTheSameDayLeavesTheLayoutAlone.
func TestANewStartOnTheSameDayLeavesTheLayoutAlone(t *testing.T) {
	h := newHarness(t)
	h.must(h.store.ReplaceCalendars(h.ctx, h.account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Work"}}))
	h.service().DayChanged(h.ctx)
	// Kept for one day only: a layout of the whole window gives it hundreds.
	wall := model.CivilTime{Year: 2026, Month: 11, Day: 6, Hour: 9}
	daily := model.EventSeries{UID: "d", Base: &model.EventDetails{Title: "Daily", Start: model.Floating(wall), End: model.Floating(wall)},
		Rule: &model.RecurrenceRule{Freq: model.Daily, Interval: 1}}
	y, m, d := h.clock.Now().In(stockholm).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, stockholm)
	_, err := h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: h.calendarNamed("Work"), Href: "/cal/d.ics", ETag: "1",
		Series: daily}, store.Window{From: today, To: today.Add(24*time.Hour - time.Second), Zone: stockholm})
	h.must(err)
	wide := calendar.Window(h.clock.Now(), stockholm)
	if n := len(h.occurrences(wide.From, wide.To)); n != 1 {
		t.Fatalf("%d held", n)
	}
	// The daemon starts again the same day: nothing is laid out again.
	again := h.service()
	again.DayChanged(h.ctx)
	if n := len(h.occurrences(wide.From, wide.To)); n != 1 {
		t.Fatalf("%d after a new start", n)
	}
	// The next day it is.
	h.clock.advance(1)
	again.DayChanged(h.ctx)
	moved := calendar.Window(h.clock.Now(), stockholm)
	if n := len(h.occurrences(moved.From, moved.To)); n <= 100 {
		t.Fatalf("%d the next day", n)
	}
}

func (h *harness) lunch(cal model.CalendarID) {
	h.t.Helper()
	start := fixedNow.Add(2 * time.Hour)
	_, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Lunch", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)),
		Reminder: new(15)}, nil, cal)
	h.must(err)
}

// CalendarSyncTests.queuedChangeReschedulesReminders: an event made here gets its reminder, and
// reaches the server, with no refresh.
func TestAQueuedChangeReschedulesTheReminders(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	c := h.coordinator(h.service(), func(cfg *mail.CoordinatorConfig) { cfg.ActionDelay = 50 * time.Millisecond })
	c.RefreshAll(h.ctx)
	if got := h.reminders(); len(got) != 0 {
		t.Fatalf("reminders %v", got)
	}
	h.start(c)
	h.lunch(h.calendarNamed("Work"))
	c.Changed(h.account.ID)
	wait.Until(t, "reminders", func() bool { return slices.Equal(h.reminders(), []string{at(2-0.25) + " Lunch"}) })
	wait.Until(t, "still queued", func() bool {
		n, err := h.store.PendingEventChangeCount(h.ctx, h.account.ID)
		return err == nil && n == 0
	})
}

// CalendarSyncTests.anOfflineEditMovesItsReminderBeforeItIsSent: told of the change (the
// coordinator tells it before the queue is sent, TestAQueuedChangeSendsTheCalendarsChangesToo),
// the reminder moves before anything reaches the server, which is out of reach.
func TestAnOfflineEditMovesItsReminderBeforeItIsSent(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	down := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		mu.Lock()
		defer mu.Unlock()
		asked++
		return httpserver.Response{Status: 503}
	})
	h := newHarness(t)
	h.account.CalDAV = down.URL + "/"
	h.must(h.store.SaveAccount(h.ctx, h.account))
	h.must(h.store.ReplaceCalendars(h.ctx, h.account.ID, []store.CalendarListing{{Href: down.URL + "/cal/", Name: "Work"}}))
	s := h.service()
	h.lunch(h.calendarNamed("Work"))
	s.Queued(h.ctx, h.account)
	mu.Lock()
	before := asked
	mu.Unlock()
	if got := h.reminders(); before != 0 || !slices.Equal(got, []string{at(2-0.25) + " Lunch"}) {
		t.Fatalf("asked %d, reminders %v", before, got)
	}
	if err := s.Changes(h.ctx, h.account); err == nil {
		t.Error("the server out of reach took the change")
	}
	if got := h.reminders(); !slices.Equal(got, []string{at(2-0.25) + " Lunch"}) {
		t.Errorf("after the send %v", got)
	}
}

// card is a synthetic vCard 4.0.
func card(uid, given, family string, extra ...string) string {
	lines := append([]string{"BEGIN:VCARD", "VERSION:4.0", "UID:" + uid, "FN:" + given + " " + family, "N:" + family + ";" + given + ";;;"}, extra...)
	return strings.Join(append(lines, "END:VCARD"), "\r\n") + "\r\n"
}

// ContactQueueTests.anEditReachesTheServerWithoutASync.
func TestAContactEditReachesTheServerWithoutASync(t *testing.T) {
	h := newHarness(t)
	book := h.carddav.AddBook("Work", false)
	h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
	c := h.coordinator(h.service(), func(cfg *mail.CoordinatorConfig) { cfg.ActionDelay = 50 * time.Millisecond })
	c.RefreshAll(h.ctx)
	h.start(c)
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	if len(all) != 1 {
		t.Fatalf("contacts %v", all)
	}
	edited := all[0].Details
	edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
	h.must(h.store.UpdateContact(h.ctx, all[0].ID, edited))
	c.Changed(h.account.ID)
	wait.Until(t, "the edit did not reach the server", func() bool { return strings.Contains(h.carddav.Cards(book)["b"], "+46 70 000 00 00") })
}

// What a sync changed is told by id: the calendar's events and the contacts, never their text.
func TestASyncTellsTheEventsAndContactsItChanged(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 2, ""), "a", work)
	h.caldav.PutEvent(eventText("b", "Review", 3, ""), "b", work)
	book := h.carddav.AddBook("Work", false)
	h.carddav.PutCard(card("b", "Bo", "Berg"), "b", book)
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	h.caldav.PutEvent(eventText("a", "Planning", 4, ""), "a", work)
	h.caldav.RemoveEvent("b", work)
	c.RefreshAll(h.ctx)
	// Nothing changed: nothing told.
	c.RefreshAll(h.ctx)
	cal, con := h.events.told()
	id := string(h.account.ID)
	if !slices.Equal(cal, []string{id + " +2 ~0 -0", id + " +0 ~1 -1"}) {
		t.Errorf("calendar %v", cal)
	}
	if !slices.Equal(con, []string{id + " +1 ~0 -0"}) {
		t.Errorf("contacts %v", con)
	}
}

// SubscriptionCoordinatorTests.refreshAllRunsSubscriptionsWithoutAccounts: a refresh fetches the
// subscribed calendars with no account at all, and keeps a failure with the subscription.
func TestARefreshFetchesTheSubscriptionsWithoutAccounts(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	status := 200
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		mu.Lock()
		defer mu.Unlock()
		if status != 200 {
			return httpserver.Response{Status: status}
		}
		return httpserver.Response{Status: 200, Body: []byte(strings.Replace(eventText("p", "Published", 5, ""), "VERSION:2.0",
			"VERSION:2.0\r\nX-WR-CALNAME:Feed", 1))}
	})
	h.must(h.store.RemoveAccount(h.ctx, h.account.ID))
	sub, err := h.store.AddSubscription(h.ctx, "k1", "127.0.0.1", "Feed", nil)
	h.must(err)
	h.must(h.secrets.Set(calendar.SubscriptionKey("k1"), model.NewSecret(feed.URL+"/feed.ics")))
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	if all := h.all(); len(all) != 1 || all[0].CalendarID != sub {
		t.Fatalf("held %v", all)
	}
	cal, _ := h.events.told()
	if !slices.Equal(cal, []string{" +1 ~0 -0"}) {
		t.Errorf("told %v", cal)
	}
	mu.Lock()
	status = 404
	mu.Unlock()
	h.clock.advance(1)
	c.RefreshAll(h.ctx)
	subs, err := h.store.Subscriptions(h.ctx)
	h.must(err)
	if subs[0].Failure != model.FailureUnpublished {
		t.Errorf("failure %q", subs[0].Failure)
	}
}

// iMIPMail is a mail carrying ics as its calendar alternative, as iMIP (RFC 6047) sends it.
func iMIPMail(ics, date string) []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: Invitation: Planning", "Date: " + date,
		"Message-ID: <" + date + "@example.org>", "MIME-Version: 1.0", `Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

func invite(sequence int, hours float64, stamp string) string {
	start := fixedNow.Add(time.Duration(hours * float64(time.Hour)))
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REQUEST", "BEGIN:VEVENT",
		"UID:inv1@example.org", "DTSTAMP:" + stamp, fmt.Sprintf("SEQUENCE:%d", sequence), "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Planning", "ORGANIZER;CN=Org:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:jk@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// InvitationIntakeTests.anInvitationWhoseBodyNeverComesHoldsBackNeitherTheOthersNorTheSync: an
// invitation's update that comes with a sync of the Inbox reaches the calendar unopened, and one
// whose body the server never sends holds back neither the update before it nor the sync.
func TestAnInvitationWhoseBodyNeverComesHoldsBackNeitherTheOthersNorTheSync(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	c := h.coordinator(h.service())
	h.imap.Deliver(iMIPMail(invite(0, 24, "20261101T080000Z"), "Thu, 05 Nov 2026 10:00:00 +0000"), "INBOX")
	c.RefreshAll(h.ctx)
	if all := h.all(); len(all) != 1 || !all[0].Occurrence.Start.Equal(fixedNow.Add(24*time.Hour)) {
		t.Fatalf("the invitation %v", all)
	}
	h.imap.Deliver(iMIPMail(invite(1, 48, "20261102T080000Z"), "Thu, 05 Nov 2026 11:00:00 +0000"), "INBOX")
	// Padded past the sample a sync takes of its text, so it does not come whole with its summary:
	// its body is the one the server withholds.
	broken := h.imap.Deliver(append(iMIPMail(invite(2, 72, "20261103T080000Z"), "Thu, 05 Nov 2026 12:00:00 +0000"),
		strings.Repeat("\r\n", 2100)...), "INBOX")
	h.imap.WithholdBody("INBOX", broken)
	c.RefreshAll(h.ctx)
	if all := h.all(); len(all) != 1 || !all[0].Occurrence.Start.Equal(fixedNow.Add(48*time.Hour)) {
		t.Fatalf("the meeting did not move: %v", all)
	}
	if err := c.LastError(h.account.ID); err != nil {
		t.Errorf("the sync failed: %v", err)
	}
}

// DAVDiscoveryTests: an account with no CalDAV or CardDAV address has them looked for once per
// process, and what is found on its own hosts is used at once.
func TestDiscoveryRunsOncePerProcessAndWhatItFindsIsSynced(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	work := h.caldav.AddCalendar("Home", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	var mu sync.Mutex
	var asked []string
	h.accounts.Probe = func(ctx context.Context, u *url.URL) (*url.URL, bool, bool) {
		mu.Lock()
		asked = append(asked, u.String())
		mu.Unlock()
		if u.Hostname() == "127.0.0.1" && strings.HasSuffix(u.Path, "/caldav") {
			return h.caldav.URL("/"), true, true
		}
		return nil, false, true
	}
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CalDAV != h.caldav.URL("/").String() || saved.CardDAV != "" {
		t.Fatalf("CalDAV %q CardDAV %q", saved.CalDAV, saved.CardDAV)
	}
	if all := h.all(); len(all) != 1 || all[0].Occurrence.Details.Title != "Planning" {
		t.Fatalf("held %v", all)
	}
	mu.Lock()
	first := len(asked)
	mu.Unlock()
	c.RefreshAll(h.ctx)
	mu.Lock()
	defer mu.Unlock()
	if first == 0 || len(asked) != first {
		t.Errorf("asked %d, then %d", first, len(asked))
	}
}

// A lookup that got no answer (an account added offline, a refresh cut short) is made again at a
// refresh five minutes later, not at every refresh before then, and what it then finds is used.
func TestDiscoverLooksAgainAfterAFailedLookup(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	var mu sync.Mutex
	online, asked := false, 0
	h.accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if !online {
			return nil, false, false
		}
		if u.Hostname() == "127.0.0.1" && strings.HasSuffix(u.Path, "/caldav") {
			return h.caldav.URL("/"), true, true
		}
		return nil, false, true
	}
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	mu.Lock()
	first := asked
	online = true
	mu.Unlock()
	h.clock.wait(time.Minute)
	c.RefreshAll(h.ctx)
	mu.Lock()
	soon := asked - first
	mu.Unlock()
	if first == 0 || soon != 0 {
		t.Fatalf("asked %d, then %d a minute later", first, soon)
	}
	h.clock.wait(4 * time.Minute)
	c.RefreshAll(h.ctx)
	mu.Lock()
	later := asked - first
	mu.Unlock()
	if later == 0 {
		t.Fatal("not asked again five minutes later")
	}
	saved, err := h.store.Account(h.ctx, h.account.ID)
	h.must(err)
	if saved.CalDAV != h.caldav.URL("/").String() {
		t.Errorf("CalDAV %q", saved.CalDAV)
	}
}

// A lookup that was answered and found nothing is not made again in this process.
func TestDiscoverDoesNotLookAgainAfterASettledNothing(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	var asked atomic.Int32
	h.accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) {
		asked.Add(1)
		return nil, false, true
	}
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	first := asked.Load()
	c.RefreshAll(h.ctx)
	if first == 0 || asked.Load() != first {
		t.Errorf("asked %d, then %d", first, asked.Load())
	}
}

// An account with its calendar and contacts turned off has neither looked for nor synced.
func TestCalDAVAndCardDAVOffAreLeftAlone(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.carddav.AddBook("Work", false)
	h.account.CalDAVOff, h.account.CardDAVOff = true, true
	h.must(h.store.SaveAccount(h.ctx, h.account))
	probed := false
	h.accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) {
		probed = true
		return nil, false, true
	}
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	if probed || len(h.caldav.Requests()) != 0 || len(h.carddav.Requests()) != 0 {
		t.Errorf("probed %v, CalDAV %d, CardDAV %d", probed, len(h.caldav.Requests()), len(h.carddav.Requests()))
	}
}

// A Graph account's calendars and contacts go over Graph: nothing here asks a DAV server for them.
func TestAGraphAccountIsLeftToGraph(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.account.CalendarVia, h.account.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	if len(h.caldav.Requests()) != 0 || len(h.carddav.Requests()) != 0 {
		t.Errorf("CalDAV %d, CardDAV %d", len(h.caldav.Requests()), len(h.carddav.Requests()))
	}
}

// A calendar's failure is the account's: its code is the account's last error.
func TestACalendarFailureIsRecordedForTheAccount(t *testing.T) {
	h := newHarness(t)
	h.account.CalDAV = h.caldav.URL("/").String()
	h.must(h.store.SaveAccount(h.ctx, h.account))
	h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	h.imap.AcceptPassword("wrong")
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	var se *mail.SyncError
	err := c.LastError(h.account.ID)
	if !errors.As(err, &se) || se.Code() != "dav.unauthorized" {
		t.Fatalf("last error %v", err)
	}
}

// A contacts failure is the account's problem in its contacts, by its code, while mail and the
// calendar work.
func TestAContactsFailureIsTheAccountsProblemInItsContacts(t *testing.T) {
	h := newHarness(t)
	h.carddav = davserver.StartCardDAV(t, davserver.Options{Password: "not the account's"})
	h.account.CardDAV = h.carddav.URL("/").String()
	h.must(h.store.SaveAccount(h.ctx, h.account))
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	if s := standing(t, c, h.account.ID); s.Area != "contacts" || s.Code != "dav.unauthorized" {
		t.Fatalf("standing %+v", s)
	}
	// The mail working again leaves the contacts failing.
	c.RefreshShown(h.ctx, mail.AllInboxes())
	if s := standing(t, c, h.account.ID); s.Area != "contacts" || s.Code != "dav.unauthorized" {
		t.Fatalf("after a mail sync: standing %+v", s)
	}
}

// Contacts turned off fail no more: their last failure goes with them.
func TestContactsTurnedOffLeaveNoProblemBehind(t *testing.T) {
	h := newHarness(t)
	h.carddav = davserver.StartCardDAV(t, davserver.Options{Password: "not the account's"})
	h.account.CardDAV = h.carddav.URL("/").String()
	h.must(h.store.SaveAccount(h.ctx, h.account))
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	h.account.CardDAVOff = true
	h.must(h.store.SaveAccount(h.ctx, h.account))
	h.must(c.AccountsChanged(h.ctx))
	c.RefreshAll(h.ctx)
	if s := standing(t, c, h.account.ID); s.Area != "" || s.Code != "" {
		t.Fatalf("standing %+v", s)
	}
}

// A part's sync cut short (its syncer retired, the account's turn not had) is no failure.
func TestACancelledSyncIsNoProblem(t *testing.T) {
	s := New(Config{})
	id := model.NewAccountID()
	s.notePart(id, mail.AreaContacts, &mail.SyncError{Kind: mail.KindCancelled})
	if area, code := s.Failing(id); area != "" || code != "" {
		t.Fatalf("failing %q %q", area, code)
	}
}

func standing(t *testing.T, c *mail.Coordinator, id model.AccountID) mail.Standing {
	t.Helper()
	s, err := c.SyncStanding(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// journal records each sync's notes.
type journal struct {
	mu    sync.Mutex
	notes []string
}

func (j *journal) NoteSync(_ model.AccountID, kind, code string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.notes = append(j.notes, kind+":"+code)
}

// Each calendar and contacts sync is noted in the journal by its code; an account without
// contacts here has none to note.
func TestEachSyncIsNotedByItsCode(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.account.CardDAV = ""
	h.must(h.store.SaveAccount(h.ctx, h.account))
	j := &journal{}
	s := New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Journal: j, Now: h.clock.Now, Zone: h.clock.Zone})
	h.must(s.Refresh(h.ctx, h.account))
	j.mu.Lock()
	defer j.mu.Unlock()
	if !slices.Equal(j.notes, []string{"calendar:"}) {
		t.Errorf("notes %v", j.notes)
	}
}

// A calendar server refusing the password is a sign-in needed, by the calendar's own code.
func TestARefusedCalendarPasswordIsTheAccountsError(t *testing.T) {
	h := newHarness(t, options{noCardDAV: true})
	h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	err := h.service().Refresh(h.ctx, h.account)
	var se *mail.SyncError
	if !errors.As(err, &se) || se.Kind != mail.KindDAV || se.Code() != "dav.unauthorized" {
		t.Fatalf("got %v", err)
	}
}

// An account removed while its refresh waits for the account's turn: the refresh ends cleanly,
// syncing nothing more, and never reaches for the syncers the removal let go.
func TestRemovingAnAccountDuringItsRefreshEndsTheRefreshCleanly(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	s := h.service()
	lock := h.locks.For(h.account.ID)
	h.must(lock.Acquire(h.ctx))
	done := make(chan error, 1)
	go func() { done <- s.Refresh(h.ctx, h.account) }()
	wait.Until(t, "the refresh never made its syncers", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.syncers[h.account.ID] != nil
	})
	s.Gone(h.account.ID)
	lock.Release()
	wait.Recv(t, "the refresh's end", done)
	if n := len(h.caldav.Requests()) + len(h.carddav.Requests()); n != 0 {
		t.Errorf("%d requests after the account was gone", n)
	}
}

// Each calendar broadcast names the calendars of its events, a removed event's too, though its row
// is gone by then.
func TestTheCalendarBroadcastNamesItsCalendars(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 2, ""), "a", work)
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	h.caldav.RemoveEvent("a", work)
	c.RefreshAll(h.ctx)
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	if len(cals) != 1 {
		t.Fatalf("%d calendars", len(cals))
	}
	h.events.mu.Lock()
	told := slices.Clone(h.events.calendars)
	h.events.mu.Unlock()
	want := []model.CalendarID{cals[0].ID}
	if len(told) != 2 || !slices.Equal(told[0], want) || !slices.Equal(told[1], want) {
		t.Fatalf("calendars told %v, want %v twice (added, then removed)", told, want)
	}
}

// An invitation that comes before the account's calendars are listed (a fresh account's first
// sync) goes in the calendar once they are, and its copy reaches the server with that sync, not
// at the next one.
func TestAnInvitationBeforeTheCalendarsReachesTheServerWithTheFirstSync(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	c := h.coordinator(h.service())
	h.imap.Deliver(iMIPMail(invite(0, 24, "20261101T080000Z"), "Thu, 05 Nov 2026 10:00:00 +0000"), "INBOX")
	c.RefreshAll(h.ctx)
	if all := h.all(); len(all) != 1 {
		t.Fatalf("the invitation %v", all)
	}
	if !onServer(h.caldav.Events(work), "inv1@example.org") {
		t.Errorf("the copy is not on the server: %v", h.caldav.Events(work))
	}
}

// An invitation fetched on its own (the Inbox watched, a message opened) puts its copy on the
// server at once, not with the next sync.
func TestAFetchedInvitationReachesTheServerAtOnce(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	s := h.service()
	c := h.coordinator(s)
	c.RefreshAll(h.ctx)
	h.imap.Deliver(iMIPMail(invite(0, 24, "20261101T080000Z"), "Thu, 05 Nov 2026 10:00:00 +0000"), "INBOX")
	c.RefreshShown(h.ctx, mail.AllInboxes())
	if all := h.all(); len(all) != 1 {
		t.Fatalf("the invitation %v", all)
	}
	if !onServer(h.caldav.Events(work), "inv1@example.org") {
		t.Errorf("the copy is not on the server: %v", h.caldav.Events(work))
	}
}

// onServer is whether one of the calendar's objects is the event with the UID.
func onServer(objects map[string]string, uid string) bool {
	for _, ics := range objects {
		if strings.Contains(ics, "UID:"+uid+"\r\n") {
			return true
		}
	}
	return false
}

// ownMeeting is the account's own meeting with bo@example.org as its guest, answering as given.
func ownMeeting(partstat string) string {
	start := fixedNow.Add(24 * time.Hour)
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT",
		"UID:own1@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:0", "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Review", "ORGANIZER:mailto:jk@example.org",
		"ATTENDEE;PARTSTAT=" + partstat + ";RSVP=TRUE:mailto:bo@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// guestReply is bo@example.org's answer by mail to the account's own meeting.
func guestReply() []byte {
	start := fixedNow.Add(24 * time.Hour)
	ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REPLY", "BEGIN:VEVENT",
		"UID:own1@example.org", "DTSTAMP:20261102T080000Z", "SEQUENCE:0", "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Review", "ORGANIZER:mailto:jk@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:bo@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
	lines := []string{"From: Bo <bo@example.org>", "To: jk@example.org", "Subject: Accepted: Review",
		"Date: Thu, 05 Nov 2026 10:00:00 +0000", "Message-ID: <reply-own1@example.org>", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "Accepted.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REPLY", "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

// A guest's answer by mail to the owner's own meeting on a server that schedules: the server has
// written it in the organiser's copy, so that copy is fetched when the answer comes in, and the
// meeting shows the guest's answer with the mail, not a calendar sync later.
func TestAGuestsAnswerOnAServerThatSchedulesBringsInTheOrganisersCopy(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(ownMeeting("NEEDS-ACTION"), "own1", work)
	c := h.coordinator(h.service())
	c.RefreshAll(h.ctx)
	h.caldav.PutEvent(ownMeeting("ACCEPTED"), "own1", work)
	h.imap.Deliver(guestReply(), "INBOX")
	c.RefreshShown(h.ctx, mail.AllInboxes())
	all := h.all()
	if len(all) != 1 {
		t.Fatalf("events %v", all)
	}
	if got := all[0].Occurrence.Details.Attendees; len(got) != 1 || got[0].Response != model.ResponseAccepted {
		t.Errorf("the guest's answer %+v", got)
	}
}

// The reminders are planned beside the caller (#178): a pause (the engine suspends) cuts the plan
// short once the system answers the reminder it holds, nothing is planned while paused, and the
// resume plans what was cut short.
func TestAPauseCutsTheRemindersShortAndTheResumePlansThem(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("a", "Planning", 2, "", alarm("-PT15M")...), "a", work)
	h.caldav.PutEvent(eventText("b", "Review", 3, "", alarm("-PT15M")...), "b", work)
	s := h.service()
	entered, held := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	h.notifier.Before = func(op, _ string) {
		if op != "schedule" {
			return
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-held
	}
	h.coordinator(s).RefreshAll(h.ctx)
	wait.Recv(t, "a reminder handed over", entered)
	paused := make(chan error, 1)
	go func() { paused <- s.PauseReminders(h.ctx) }()
	wait.Until(t, "the pause waiting for the plan running", func() bool { return s.replans.settling.Load() == 1 })
	select {
	case err := <-paused:
		t.Fatalf("paused while the system still held a reminder: %v", err)
	default:
	}
	release()
	if err := wait.Recv(t, "the pause's end", paused); err != nil {
		t.Fatal(err)
	}
	if n := len(h.notifier.Pending()); n != 1 {
		t.Fatalf("%d handed over, want the one the system held", n)
	}
	s.Replan(h.ctx)
	if n := len(h.reminders()); n != 1 {
		t.Fatalf("%d handed over while paused", n)
	}
	s.ResumeReminders()
	if got := h.reminders(); !slices.Equal(got, []string{at(2-0.25) + " Planning", at(3-0.25) + " Review"}) {
		t.Fatalf("after the resume %v", got)
	}
}
