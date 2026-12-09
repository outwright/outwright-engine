// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/fakes/davserver"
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

func (h *calHarness) lastMultiget() []string {
	all := h.server.Multigets()
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

// bothWays runs a test with and without sync-collection.
func bothWays(t *testing.T, test func(t *testing.T, syncCollection bool)) {
	for _, sc := range []bool{true, false} {
		name := "sync-collection"
		if !sc {
			name = "etags"
		}
		t.Run(name, func(t *testing.T) { test(t, sc) })
	}
}

func TestTheFirstSyncBringsEveryEventCalendar(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	home := h.server.AddCalendar("Home", davserver.Calendar{Color: "#FF8800"})
	tasks := h.server.AddCalendar("Tasks", davserver.Calendar{Components: []string{"VTODO"}})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	h.server.PutEvent(eventText("b", "Dentist", 30, ""), "b", home)
	h.server.PutEvent(eventText("c", "Weekly", 2, "FREQ=WEEKLY;COUNT=3"), "c", home)
	h.server.PutEvent(eventText("t", "Not an event", 24, ""), "t", tasks)
	h.sync(h.syncer())
	calendars, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	var names []string
	for _, c := range calendars {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"Home", "Work"}) || calendars[0].Color != 0xFF8800 {
		t.Errorf("calendars = %+v", calendars)
	}
	if got := h.heldTitles(); !slices.Equal(got, []string{"Dentist", "Planning", "Weekly"}) {
		t.Errorf("titles = %v", got)
	}
	weekly := 0
	for _, o := range h.occurrences() {
		if o.Occurrence.Details.Title == "Weekly" {
			weekly++
		}
	}
	if weekly != 3 {
		t.Errorf("%d weekly occurrences", weekly)
	}
}

func TestALaterSyncAppliesChangesAndRemovals(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		h.server.PutEvent(eventText("b", "Review", 24, ""), "b", work)
		s := h.syncer()
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning", "Review"}) {
			t.Fatalf("titles = %v", got)
		}
		h.server.PutEvent(eventText("a", "Planning (moved)", 48, ""), "a", work)
		h.server.RemoveEvent("b", work)
		h.server.PutEvent(eventText("c", "Retro", 24, ""), "c", work)
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning (moved)", "Retro"}) {
			t.Errorf("titles = %v", got)
		}
		if moved := h.event("Planning (moved)"); !moved.Occurrence.Start.Equal(syncNow.Add(48 * time.Hour)) {
			t.Errorf("start = %v", moved.Occurrence.Start)
		}
	})
}

func TestAnInvalidTokenFallsBackToAFullListing(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	h.server.PutEvent(eventText("b", "Review", 24, ""), "b", work)
	s := h.syncer()
	h.sync(s)
	h.server.ForgetSyncTokens()
	h.server.PutEvent(eventText("a", "Planning 2", 24, ""), "a", work)
	h.server.RemoveEvent("b", work)
	h.sync(s)
	if got := h.heldTitles(); !slices.Equal(got, []string{"Planning 2"}) {
		t.Errorf("titles = %v", got)
	}
	// The new token works: nothing changed, nothing fetched.
	asked := h.multigets()
	h.sync(s)
	if h.multigets() != asked {
		t.Error("fetched with nothing changed")
	}
}

func TestAServerWithoutSyncCollectionUsesETags(t *testing.T) {
	h := withCalendars(t, false, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	h.server.PutEvent(eventText("b", "Review", 24, ""), "b", work)
	s := h.syncer()
	h.sync(s)
	h.server.PutEvent(eventText("b", "Review 2", 24, ""), "b", work)
	h.sync(s)
	if got := h.heldTitles(); !slices.Equal(got, []string{"Planning", "Review 2"}) {
		t.Errorf("titles = %v", got)
	}
	// Only the changed event was fetched.
	if got := h.lastMultiget(); !slices.Equal(got, []string{"/calendars/c1/b.ics"}) {
		t.Errorf("last multiget = %v", got)
	}
	reported := slices.ContainsFunc(h.server.Requests(), func(r davserver.Request) bool { return r.Method == "REPORT" })
	if !reported {
		t.Error("no REPORT")
	}
}

func TestAMovedWindowListsAgain(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	// Two years ahead at noon: just past the window's end (two years from the start of today in
	// Stockholm), inside it a day later.
	hours := syncNow.AddDate(2, 0, 0).Sub(syncNow).Hours()
	h.server.PutEvent(eventText("far", "Far ahead", hours, ""), "far", work)
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	if got := h.heldTitles(); !slices.Equal(got, []string{"Planning"}) {
		t.Fatalf("titles = %v", got)
	}
	h.clock.advance(1)
	h.sync(s)
	if got := h.heldTitles(); !slices.Equal(got, []string{"Far ahead", "Planning"}) {
		t.Errorf("titles = %v", got)
	}
}

func TestARefusedObjectIsCountedAndNotFetchedAgain(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		var alarms []string
		for range 11 {
			alarms = append(alarms, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM")
		}
		h.server.PutEvent(eventText("loud", "Too many alarms", 24, "", alarms...), "loud", work)
		// Cut short (and with a rule, so that the fake lists it).
		h.server.PutEvent("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:broken\r\nRRULE:FREQ=DAILY\r\n", "broken", work)
		// A series that ended long ago: listed (it has a rule), not held.
		h.server.PutEvent(eventText("old", "Old series", -5*365*24, "FREQ=DAILY;COUNT=2"), "old", work)
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		h.server.PutEvent(eventText("b", "Review", 24, ""), "b", work)
		s := h.syncer()
		h.sync(s)
		cal := h.calendar("Work")
		refused := func() int {
			n, err := h.store.RefusedEventCount(h.ctx, cal.ID)
			h.must(err)
			return n
		}
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning", "Review"}) {
			t.Errorf("titles = %v", got)
		}
		if n := refused(); n != 2 {
			t.Errorf("%d refused", n)
		}

		// Nothing changed: nothing is fetched.
		asked := h.multigets()
		h.sync(s)
		if h.multigets() != asked {
			t.Error("fetched with nothing changed")
		}

		// One event changed: only it is fetched.
		h.server.PutEvent(eventText("b", "Review 2", 24, ""), "b", work)
		h.sync(s)
		if got := h.lastMultiget(); !slices.Equal(got, []string{"/calendars/c1/b.ics"}) {
			t.Errorf("last multiget = %v", got)
		}
		if n := refused(); n != 2 {
			t.Errorf("%d refused", n)
		}

		// Mended on the server, it is read and no longer counted.
		h.server.PutEvent(eventText("loud", "Two alarms", 24, "", alarm("-PT5M")...), "loud", work)
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning", "Review 2", "Two alarms"}) {
			t.Errorf("titles = %v", got)
		}
		if n := refused(); n != 1 {
			t.Errorf("%d refused", n)
		}

		// Gone from the server, it is forgotten.
		h.server.RemoveEvent("broken", work)
		h.sync(s)
		if n := refused(); n != 0 {
			t.Errorf("%d refused", n)
		}
	})
}

// oversized is an object past the 2 MiB cap: a description of 2.1 MB.
func oversized(uid, title string) string {
	return eventText(uid, title, 24, "", "DESCRIPTION:"+strings.Repeat("a", 2_100_000))
}

func TestAnObjectPastTheCapIsRefusedAndKept(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		s := h.syncer()
		h.sync(s)
		h.server.PutEvent(oversized("a", "Planning, long"), "a", work)
		h.server.PutEvent(oversized("b", "Big"), "b", work)
		h.sync(s)
		cal := h.calendar("Work")
		// The copy held stays; both are counted.
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning"}) {
			t.Errorf("titles = %v", got)
		}
		if n, err := h.store.RefusedEventCount(h.ctx, cal.ID); err != nil || n != 2 {
			t.Errorf("%d refused, %v", n, err)
		}
		h.server.PutEvent(eventText("c", "Retro", 24, ""), "c", work)
		h.sync(s)
		if got := h.lastMultiget(); !slices.Equal(got, []string{"/calendars/c1/c.ics"}) {
			t.Errorf("last multiget = %v", got)
		}
		if got := h.heldTitles(); !slices.Equal(got, []string{"Planning", "Retro"}) {
			t.Errorf("titles = %v", got)
		}
	})
}

func TestADeleteOfAnObjectPastTheCapIsNotDone(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
	h.server.PutEvent(oversized("a", "Planning, long"), "a", work)
	h.runChanges(s)
	if _, ok := h.server.Events(work)["a"]; !ok {
		t.Error("deleted")
	}
	if !h.eventByID(held.ID).ChangeFailed {
		t.Error("not marked failed")
	}
}

func TestTheOwnersCreateEditAndDeleteReachTheServer(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("kept", "Planning", 24, "", "X-OTHER-APP:keep me"), "kept", work)
	s := h.syncer()
	h.sync(s)
	cal := h.calendar("Work")

	// Create.
	fifteen := 15
	made, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Lunch", Start: model.UTCTime(syncNow.Add(5 * time.Hour)),
		End: model.UTCTime(syncNow.Add(6 * time.Hour)), Reminder: &fifteen}, nil, cal.ID)
	h.must(err)
	h.runChanges(s)
	var created *model.EventSeries
	for _, series := range h.serverSeries(work) {
		if series.Base != nil && series.Base.Title == "Lunch" {
			created = &series
		}
	}
	if created == nil || !strings.HasPrefix(created.UID, "urn:uuid:") || created.Base.Reminder == nil || *created.Base.Reminder != 15 {
		t.Fatalf("created = %+v", created)
	}
	if held, ok, err := h.store.Series(h.ctx, made); err != nil || !ok || held.UID != created.UID {
		t.Errorf("held = %+v, %v, %v", held.UID, ok, err)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}

	// Edit.
	kept := h.event("Planning")
	details := kept.Occurrence.Details
	details.Title = "Planning, renamed"
	h.must(h.store.UpdateEvent(h.ctx, kept.ID, details, nil, model.EditScope{}))
	h.runChanges(s)
	if text := h.server.Events(work)["kept"]; !strings.Contains(text, "X-OTHER-APP:keep me") {
		t.Errorf("unknown property lost: %q", text)
	}
	renamed := ""
	for _, series := range h.serverSeries(work) {
		if series.UID == "kept" && series.Base != nil {
			renamed = series.Base.Title
		}
	}
	if renamed != "Planning, renamed" {
		t.Errorf("server title %q", renamed)
	}

	// A second sync takes the server's copy as it is.
	h.sync(s)
	if got := h.heldTitles(); !slices.Equal(got, []string{"Lunch", "Planning, renamed"}) {
		t.Errorf("titles = %v", got)
	}

	// Delete.
	h.must(h.store.DeleteEvent(h.ctx, kept.ID, model.EditScope{}))
	h.must(h.store.DeleteEvent(h.ctx, made, model.EditScope{}))
	h.runChanges(s)
	if left := h.server.Events(work); len(left) != 0 {
		t.Errorf("left on the server: %v", len(left))
	}
	if got := h.heldTitles(); len(got) != 0 {
		t.Errorf("titles = %v", got)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

// lostCreate makes Lunch, sends its create and loses the answer; the server's object is returned
// with its name.
func (h *calHarness) lostCreate(s *Syncer, work *url.URL, details model.EventDetails) (model.EventID, string, string) {
	h.t.Helper()
	made, err := h.store.CreateEvent(h.ctx, details, nil, h.calendar("Work").ID)
	h.must(err)
	h.server.DropNextPutAnswer()
	if err := s.RunChanges(h.ctx); err == nil {
		h.t.Fatal("a lost answer was no error")
	}
	if n := h.pending(); n != 1 {
		h.t.Fatalf("%d pending", n)
	}
	for name, text := range h.server.Events(work) {
		return made, name, text
	}
	h.t.Fatal("the create did not land")
	return 0, "", ""
}

func lunch() model.EventDetails {
	return model.EventDetails{Title: "Lunch", Start: model.UTCTime(syncNow), End: model.UTCTime(syncNow.Add(time.Hour))}
}

func TestARetriedCreateKeepsAnotherClientsChange(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	s := h.syncer()
	h.sync(s)
	made, name, text := h.lostCreate(s, work, lunch())
	// Another client edits it before the retry.
	h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch", "SUMMARY:Lunch at noon\r\nX-OTHER-APP:theirs", 1), name, work)

	h.runChanges(s)
	after := h.server.Events(work)[name]
	if !strings.Contains(after, "X-OTHER-APP:theirs") || !strings.Contains(after, "SUMMARY:Lunch at noon") {
		t.Errorf("server = %q", after)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
	if got := h.eventByID(made).Occurrence.Details.Title; got != "Lunch at noon" {
		t.Errorf("title %q", got)
	}
}

func TestARetriedCreateWritesLaterEditsOverTheServersCopy(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	s := h.syncer()
	h.sync(s)
	made, name, text := h.lostCreate(s, work, lunch())
	h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch", "SUMMARY:Lunch\r\nX-OTHER-APP:theirs", 1), name, work)
	renamed := lunch()
	renamed.Place = "Café"
	h.must(h.store.UpdateEvent(h.ctx, made, renamed, nil, model.EditScope{}))

	h.runChanges(s)
	after := h.server.Events(work)[name]
	if !strings.Contains(after, "X-OTHER-APP:theirs") || !strings.Contains(after, "LOCATION:Café") {
		t.Errorf("server = %q", after)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

// retriedCreate: a create sent, its answer lost; the server's copy then gets theirs as its title,
// and the owner edits the event with ours before the retry. It is the server's series after it.
func retriedCreate(t *testing.T, theirs string, ours func(*model.EventDetails)) model.EventSeries {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	s := h.syncer()
	h.sync(s)
	made, name, text := h.lostCreate(s, work, lunch())
	h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch", "SUMMARY:"+theirs, 1), name, work)
	edited := lunch()
	ours(&edited)
	h.must(h.store.UpdateEvent(h.ctx, made, edited, nil, model.EditScope{}))
	h.runChanges(s)
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
	series := h.serverSeries(work)
	if len(series) != 1 || series[0].Base == nil {
		t.Fatalf("server = %+v", series)
	}
	return series[0]
}

func TestARetriedCreateKeepsTheirFieldAndOurs(t *testing.T) {
	server := retriedCreate(t, "Lunch at noon", func(d *model.EventDetails) { d.Place = "Café" })
	if server.Base.Title != "Lunch at noon" || server.Base.Place != "Café" {
		t.Errorf("server = %+v", server.Base)
	}
}

func TestARetriedCreateWithTheSameFieldChangedTakesTheOwners(t *testing.T) {
	server := retriedCreate(t, "Lunch at noon", func(d *model.EventDetails) { d.Title = "Team lunch" })
	if server.Base.Title != "Team lunch" {
		t.Errorf("server = %+v", server.Base)
	}
}

func TestACreateDeletedBeforeSendingSendsNothing(t *testing.T) {
	h := withCalendars(t, true, true)
	h.server.AddCalendar("Work", davserver.Calendar{})
	s := h.syncer()
	h.sync(s)
	made, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Never mind", Start: model.UTCTime(syncNow),
		End: model.UTCTime(syncNow.Add(10 * time.Minute))}, nil, h.calendar("Work").ID)
	h.must(err)
	h.must(h.store.DeleteEvent(h.ctx, made, model.EditScope{}))
	before := len(h.server.Requests())
	h.runChanges(s)
	if after := len(h.server.Requests()); after != before {
		t.Errorf("%d requests", after-before)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

func TestAnOccurrenceEditReachesTheServerAsAnOverride(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("w", "Standup", 20, "FREQ=DAILY;COUNT=5"), "w", work)
	s := h.syncer()
	h.sync(s)
	var standups []model.CalendarEvent
	for _, o := range h.occurrences() {
		if o.Occurrence.Details.Title == "Standup" {
			standups = append(standups, o)
		}
	}
	if len(standups) < 2 || standups[1].Occurrence.RecurrenceID == nil {
		t.Fatalf("occurrences = %+v", standups)
	}
	second := standups[1]
	recurrence := *second.Occurrence.RecurrenceID
	details := second.Occurrence.Details
	details.Title = "Standup, later"
	details.Start = model.UTCTime(second.Occurrence.Start.Add(time.Hour))
	details.End = model.UTCTime(second.Occurrence.End.Add(time.Hour))
	h.must(h.store.UpdateEvent(h.ctx, second.ID, details, nil, model.EditScope{Occurrence: &recurrence}))
	h.runChanges(s)
	series := h.serverSeries(work)
	if len(series) != 1 || series[0].Rule == nil || series[0].Rule.Count == nil || *series[0].Rule.Count != 5 {
		t.Fatalf("server = %+v", series)
	}
	if len(series[0].Overrides) != 1 || series[0].Overrides[0].RecurrenceID != recurrence ||
		series[0].Overrides[0].Details.Title != "Standup, later" {
		t.Errorf("overrides = %+v", series[0].Overrides)
	}
	h.sync(s)
	shown, later := 0, 0
	for _, o := range h.occurrences() {
		shown++
		if o.Occurrence.Details.Title == "Standup, later" {
			later++
		}
	}
	if shown != 5 || later != 1 {
		t.Errorf("%d shown, %d later", shown, later)
	}
}

func TestAConflictKeepsTheOwnEditAndTheServersVersion(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	mine := held.Occurrence.Details
	mine.Title = "Mine"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
	h.server.PutEvent(eventText("a", "Theirs", 24, ""), "a", work)
	h.sync(s)
	shown := h.event("Theirs")
	if shown.ID != held.ID {
		t.Errorf("another event: %v", shown.ID)
	}
	if shown.Conflict == nil || shown.Conflict.Kind != model.EditUpdate || shown.Conflict.Details.Title != "Mine" {
		t.Errorf("conflict = %+v", shown.Conflict)
	}
	if series := h.serverSeries(work); len(series) != 1 || series[0].Base.Title != "Theirs" {
		t.Errorf("server = %+v", series)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

// The owner edits an event the server's copy of which changed since it was read: the write meets
// a 412, the server's copy is fetched, and both are kept. The server's copy is shown, the owner's
// change held beside it to apply again; neither is written over the other.
func TestAnEditMeetingAChangedServerCopyIsMerged(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, "", "X-OTHER-APP:theirs"), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	mine := held.Occurrence.Details
	mine.Place = "Room 1"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
	theirs := eventText("a", "Theirs", 24, "", "X-OTHER-APP:theirs")
	h.server.PutEvent(theirs, "a", work)
	etag := h.server.ETag("a", work)

	h.runChanges(s)

	// The write was conditional, and refused.
	puts := 0
	for _, r := range h.server.Requests() {
		if r.Method == "PUT" {
			puts++
		}
	}
	if puts != 1 {
		t.Errorf("%d PUTs", puts)
	}
	if h.server.Events(work)["a"] != theirs || h.server.ETag("a", work) != etag {
		t.Error("the server's copy was written over")
	}
	shown := h.eventByID(held.ID)
	if shown.Occurrence.Details.Title != "Theirs" || shown.Occurrence.Details.Place != "" {
		t.Errorf("shown = %+v", shown.Occurrence.Details)
	}
	if shown.Conflict == nil || shown.Conflict.Details == nil || shown.Conflict.Details.Place != "Room 1" {
		t.Fatalf("the owner's change was lost: %+v", shown.Conflict)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}

	// Applied again, the owner's change goes over the server's version, which it now names.
	h.must(h.store.ApplyEventConflictAgain(h.ctx, held.ID))
	h.runChanges(s)
	after := h.server.Events(work)["a"]
	if !strings.Contains(after, "LOCATION:Room 1") || !strings.Contains(after, "X-OTHER-APP:theirs") {
		t.Errorf("server = %q", after)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

func TestAnEditDuringASendThatMeetsAConflictIsHeld(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	first := held.Occurrence.Details
	first.Place = "Room 1"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, first, nil, model.EditScope{}))
	// Another client renames the event, and the owner edits again while the send is in flight.
	h.server.PutEvent(eventText("a", "Theirs", 24, ""), "a", work)
	second := first
	second.Place = "Room 2"
	var edited error = errors.New("not run")
	h.server.BeforeNextPut(func() { edited = h.store.UpdateEvent(h.ctx, held.ID, second, nil, model.EditScope{}) })
	h.runChanges(s)
	h.sync(s)
	if edited != nil {
		t.Fatalf("edit during the send: %v", edited)
	}
	server := h.serverSeries(work)
	if len(server) != 1 || server[0].Base.Title != "Theirs" || server[0].Base.Place != "" {
		t.Errorf("server = %+v", server)
	}
	shown := h.event("Theirs")
	if shown.ID != held.ID {
		t.Errorf("another event: %v", shown.ID)
	}
	if shown.Conflict == nil || shown.Conflict.Kind != model.EditUpdate || shown.Conflict.Details.Place != "Room 2" ||
		shown.Conflict.Details.Title != "Planning" {
		t.Errorf("conflict = %+v", shown.Conflict)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

func TestADeleteThatMeetsAConflictIsAFailedChange(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
	serverText := eventText("a", "Theirs", 24, "")
	h.server.PutEvent(serverText, "a", work)
	h.sync(s)
	if h.server.Events(work)["a"] != serverText {
		t.Error("the server's copy changed")
	}
	shown := h.event("Theirs")
	if shown.ID != held.ID || !shown.ChangeFailed || shown.Conflict != nil {
		t.Errorf("shown = %+v", shown)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

func TestDiscardingAFailedChangeFetchesTheServersLatestVersion(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		s := h.syncer()
		h.sync(s)
		held := h.event("Planning")
		h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
		h.server.PutEvent(eventText("a", "Theirs", 24, ""), "a", work)
		h.sync(s)
		if !h.eventByID(held.ID).ChangeFailed {
			t.Fatal("not failed")
		}
		// The server changes it again while the failure waits for the owner.
		h.server.PutEvent(eventText("a", "Latest", 24, ""), "a", work)
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Theirs"}) {
			t.Errorf("titles = %v", got)
		}

		h.must(DiscardFailedChange(h.ctx, h.store, held.ID))
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Latest"}) {
			t.Errorf("titles = %v", got)
		}
		// Its ETag is the current one: a delete is taken rather than refused.
		h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
		h.runChanges(s)
		if _, ok := h.server.Events(work)["a"]; ok {
			t.Error("not deleted")
		}
	})
}

// A Discard drops the calendar's sync token, and the sync after it lists the window again rather
// than asking for every change since the start: an object far outside the window is not fetched.
func TestADiscardNeverListsTheWholeCalendar(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		hours := syncNow.AddDate(5, 0, 0).Sub(syncNow).Hours()
		h.server.PutEvent(eventText("far", "Far ahead", hours, ""), "far", work)
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		s := h.syncer()
		h.sync(s)
		held := h.event("Planning")
		h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
		h.server.PutEvent(eventText("a", "Theirs", 24, ""), "a", work)
		h.sync(s)
		h.must(DiscardFailedChange(h.ctx, h.store, held.ID))
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Theirs"}) {
			t.Errorf("titles = %v", got)
		}
		skipped, err := h.store.SkippedEvents(h.ctx, h.calendar("Work").ID)
		h.must(err)
		for href := range skipped {
			if strings.Contains(href, "far") {
				t.Errorf("%s was fetched", href)
			}
		}
	})
}

func TestAGoneCalendarFailsAQueuedChange(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	mine := held.Occurrence.Details
	mine.Title = "Mine"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
	h.server.RemoveCalendar(work)
	h.sync(s)
	if !h.eventByID(held.ID).ChangeFailed {
		t.Error("not failed")
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

func TestAnEventFollowsTheAccountsAddressWithoutASync(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("o", "Mine later", 24, "", "ORGANIZER:mailto:new@example.org"), "o", work)
	h.sync(h.syncer())
	if h.event("Mine later").IsEditable {
		t.Error("editable before the address changed")
	}
	renamed := h.account
	renamed.Email = "new@example.org"
	h.must(h.store.SaveAccount(h.ctx, renamed))
	if !h.event("Mine later").IsEditable {
		t.Error("not editable after the address changed")
	}
}

func TestAnAccountWithoutCalDAVSyncsNothing(t *testing.T) {
	h := withCalendars(t, true, false)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	h.sync(h.syncer())
	h.runChanges(h.syncer())
	if n := len(h.server.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
	if all, err := h.store.Calendars(h.ctx, h.account.ID); err != nil || len(all) != 0 {
		t.Errorf("calendars = %+v, %v", all, err)
	}
}

// A failure of the account's setup (a redirect off the trusted hosts) stops the queue and keeps
// the change for when it is put right; the owner has to act, so it is not worth trying again as
// it is.
func TestASetupFailureKeepsTheChangeQueued(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	mine := held.Occurrence.Details
	mine.Title = "Mine"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
	h.server.Redirect(work.Path+"a.ics", "https://elsewhere.example.net/a.ics")
	err := s.RunChanges(h.ctx)
	var se *SyncError
	if !errors.As(err, &se) || se.Code() != "dav.off_domain_redirect" || se.Retryable() {
		t.Fatalf("err = %v", err)
	}
	if n := h.pending(); n != 1 {
		t.Errorf("%d pending after a setup failure", n)
	}
}

// A series skipped for having no occurrence in the window is fetched again once the window has
// moved, and kept when it now has one.
func TestASkippedSeriesIsFetchedAgainWhenTheWindowMoves(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		hours := syncNow.AddDate(2, 0, 0).Sub(syncNow).Hours()
		// With a rule, so that the fake lists it whatever the window.
		h.server.PutEvent(eventText("far", "Far ahead", hours, "FREQ=DAILY;COUNT=1"), "far", work)
		s := h.syncer()
		h.sync(s)
		if got := h.heldTitles(); len(got) != 0 {
			t.Fatalf("titles = %v", got)
		}
		h.clock.advance(1)
		h.sync(s)
		if got := h.heldTitles(); !slices.Equal(got, []string{"Far ahead"}) {
			t.Errorf("titles = %v", got)
		}
	})
}

// A calendar the server says has not changed (the same sync token or ctag) is not listed again.
func TestAnUnchangedCalendarIsNotListedAgain(t *testing.T) {
	bothWays(t, func(t *testing.T, sc bool) {
		h := withCalendars(t, sc, true)
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		s := h.syncer()
		h.sync(s)
		before := len(h.server.Requests())
		h.sync(s)
		for _, r := range h.server.Requests()[before:] {
			if r.Method == "REPORT" {
				t.Errorf("%s %s", r.Method, r.Path)
			}
		}
	})
}

// An update whose answer was lost landed: the next round meets a 412 over its own write, and
// takes it as done rather than as a conflict.
func TestAnUpdateWhoseAnswerWasLostIsDoneNotAConflict(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
	s := h.syncer()
	h.sync(s)
	held := h.event("Planning")
	mine := held.Occurrence.Details
	mine.Place = "Room 1"
	h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
	h.server.DropNextPutAnswer()
	if err := s.RunChanges(h.ctx); err == nil {
		t.Fatal("a lost answer was no error")
	}
	h.runChanges(s)
	shown := h.eventByID(held.ID)
	if shown.Conflict != nil || shown.ChangeFailed || shown.Occurrence.Details.Place != "Room 1" {
		t.Errorf("shown = %+v", shown)
	}
	if n := h.pending(); n != 0 {
		t.Errorf("%d pending", n)
	}
}

// A retried create's merge keeps a rule only the server's copy changed.
func TestARetriedCreateKeepsTheirRule(t *testing.T) {
	h := withCalendars(t, true, true)
	work := h.server.AddCalendar("Work", davserver.Calendar{})
	s := h.syncer()
	h.sync(s)
	made, name, text := h.lostCreate(s, work, lunch())
	h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch", "SUMMARY:Lunch\r\nRRULE:FREQ=DAILY;COUNT=3", 1), name, work)
	edited := lunch()
	edited.Place = "Café"
	h.must(h.store.UpdateEvent(h.ctx, made, edited, nil, model.EditScope{}))
	h.runChanges(s)
	series := h.serverSeries(work)
	if len(series) != 1 || series[0].Rule == nil || series[0].Base.Place != "Café" {
		t.Errorf("server = %+v", series)
	}
}
