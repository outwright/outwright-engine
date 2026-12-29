// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/store"
)

// The tests of Tests/OutwrightSyncTests/ReminderPlanTests.swift, and the reminders following the
// store as the coordinator-level CalendarSyncTests check them.

type occurrenceText struct {
	reminder     *int
	status       model.EventStatus
	recurrenceID *model.EventTime
	title, place string
}

// occurrence is an occurrence of event id starting at start, an hour long, reminded 15 minutes
// before unless o says otherwise.
func occurrence(id int64, start time.Time, o occurrenceText) model.CalendarEvent {
	if o.title == "" {
		o.title = "Meeting"
	}
	if o.reminder == nil {
		o.reminder = new(15)
	}
	if *o.reminder < 0 {
		o.reminder = nil
	}
	d := model.EventDetails{Title: o.title, Place: o.place, Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)),
		Reminder: o.reminder, Status: o.status}
	return model.CalendarEvent{ID: model.EventID(id), CalendarID: 1, AccountID: "a1", IsSeries: o.recurrenceID != nil,
		Occurrence: model.Occurrence{RecurrenceID: o.recurrenceID, Details: d, Start: start, End: start.Add(time.Hour)}}
}

// none is no reminder.
var none = new(-1)

func plannedEvents(planned []Reminder) []model.EventID {
	out := make([]model.EventID, 0, len(planned))
	for _, p := range planned {
		out = append(out, p.Event)
	}
	return out
}

func TestThePlanKeepsTheNearest64(t *testing.T) {
	var all []model.CalendarEvent
	for i := 1; i <= 200; i++ {
		all = append(all, occurrence(int64(i), syncNow.Add(time.Duration(201-i)*time.Hour), occurrenceText{}))
	}
	shuffled := slices.Clone(all)
	rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	planned := PlanReminders(shuffled, syncNow, ReminderLimit, syncZone)
	if len(planned) != 64 {
		t.Fatalf("%d planned", len(planned))
	}
	if !slices.IsSortedFunc(planned, func(a, b Reminder) int { return a.Fire.Compare(b.Fire) }) {
		t.Error("not nearest first")
	}
	nearest := slices.Clone(all)
	slices.SortFunc(nearest, func(a, b model.CalendarEvent) int { return a.Occurrence.Start.Compare(b.Occurrence.Start) })
	var want []model.EventID
	for _, e := range nearest[:64] {
		want = append(want, e.ID)
	}
	if !slices.Equal(plannedEvents(planned), want) {
		t.Errorf("planned %v", plannedEvents(planned))
	}
	if !planned[0].Fire.Equal(syncNow.Add(time.Hour - 15*time.Minute)) {
		t.Errorf("first fires %v", planned[0].Fire)
	}
	if n := len(PlanReminders(all, syncNow, 3, syncZone)); n != 3 {
		t.Errorf("limit 3 planned %d", n)
	}
}

func TestPastAndCancelledAreSkipped(t *testing.T) {
	planned := PlanReminders([]model.CalendarEvent{
		occurrence(1, syncNow.Add(-time.Hour), occurrenceText{}),
		// Starts in ten minutes: its fifteen-minute reminder is past.
		occurrence(2, syncNow.Add(10*time.Minute), occurrenceText{}),
		occurrence(3, syncNow.Add(2*time.Hour), occurrenceText{status: model.StatusCancelled}),
		occurrence(4, syncNow.Add(2*time.Hour), occurrenceText{reminder: none}),
		occurrence(5, syncNow.Add(2*time.Hour), occurrenceText{title: "Review", place: "Room 4"}),
	}, syncNow, ReminderLimit, syncZone)
	if !slices.Equal(plannedEvents(planned), []model.EventID{5}) {
		t.Fatalf("planned %v", plannedEvents(planned))
	}
	if planned[0].Title != "Review" || !planned[0].Fire.Equal(syncNow.Add(2*time.Hour-15*time.Minute)) {
		t.Errorf("%+v", planned[0])
	}
}

// A reminder far ahead of any real one is planned all the same, without a trap; one past what a
// whole number of minutes before a start can hold is not.
func TestFarOffTimesAreSafe(t *testing.T) {
	far := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	huge := new(math.MaxInt)
	planned := PlanReminders([]model.CalendarEvent{
		occurrence(1, far, occurrenceText{}),
		occurrence(2, syncNow.Add(time.Hour), occurrenceText{reminder: huge}),
	}, syncNow, ReminderLimit, syncZone)
	if !slices.Equal(plannedEvents(planned), []model.EventID{1}) {
		t.Fatalf("planned %v", plannedEvents(planned))
	}
}

func TestTheIdentifierIsStablePerOccurrence(t *testing.T) {
	start := syncNow.Add(24 * time.Hour)
	recurrence := model.UTCTime(start)
	first := PlanReminders([]model.CalendarEvent{occurrence(7, start, occurrenceText{recurrenceID: &recurrence})}, syncNow, ReminderLimit, syncZone)
	again := PlanReminders([]model.CalendarEvent{occurrence(7, start, occurrenceText{reminder: new(30), recurrenceID: &recurrence,
		title: "Renamed"})}, syncNow, ReminderLimit, syncZone)
	if len(first) != 1 || len(again) != 1 {
		t.Fatalf("%v %v", first, again)
	}
	if first[0].ID != "outwright.event.7."+strconv.FormatInt(start.Unix(), 10) || first[0].ID != again[0].ID {
		t.Errorf("ids %q %q", first[0].ID, again[0].ID)
	}
	if first[0].Occurrence == nil || *first[0].Occurrence != recurrence {
		t.Errorf("occurrence %v", first[0].Occurrence)
	}
	nextStart := start.Add(7 * 24 * time.Hour)
	nextID := model.UTCTime(nextStart)
	next := PlanReminders([]model.CalendarEvent{occurrence(7, nextStart, occurrenceText{recurrenceID: &nextID})}, syncNow, ReminderLimit, syncZone)
	other := PlanReminders([]model.CalendarEvent{occurrence(8, start, occurrenceText{})}, syncNow, ReminderLimit, syncZone)
	if next[0].ID == first[0].ID || other[0].ID == first[0].ID {
		t.Errorf("ids %q %q %q", first[0].ID, next[0].ID, other[0].ID)
	}
}

// The body is the occurrence's time, with its day when it is not today, and its place.
func TestTheBodyIsTheTimeAndThePlace(t *testing.T) {
	start := time.Date(2026, 11, 6, 9, 0, 0, 0, syncZone)
	now := time.Date(2026, 11, 6, 7, 0, 0, 0, syncZone)
	planned := PlanReminders([]model.CalendarEvent{
		occurrence(1, start, occurrenceText{place: " Room 4 "}),
		occurrence(2, start.Add(time.Minute), occurrenceText{}),
		occurrence(3, start.AddDate(0, 0, 1), occurrenceText{}),
	}, now, ReminderLimit, syncZone)
	var bodies []string
	for _, p := range planned {
		bodies = append(bodies, p.Body)
	}
	want := []string{"09:00–10:00 · Room 4", "09:01–10:01", "Sat 7 Nov 09:00–10:00"}
	if !slices.Equal(bodies, want) {
		t.Errorf("bodies %q", bodies)
	}
}

// remindHarness is a store with a calendar (never synced), and reminders handed to a fake notifier.
type remindHarness struct {
	*calHarness
	notifier *fake.Notifier
	cal      model.CalendarID
}

func withReminders(t *testing.T) *remindHarness {
	h := &remindHarness{calHarness: withCalendars(t, true, true), notifier: &fake.Notifier{}}
	h.must(h.store.ReplaceCalendars(h.ctx, h.account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Work"}}))
	h.cal = h.calendar("Work").ID
	return h
}

func (h *remindHarness) reminders() *Reminders {
	return NewReminders(RemindersConfig{Store: h.store, Notifier: h.notifier, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }})
}

// lunch keeps an event an hour long, hours from now, reminded 15 minutes before, as the server's.
func (h *remindHarness) lunch(href string, hours float64) {
	start := syncNow.Add(time.Duration(hours * float64(time.Hour)))
	d := model.EventDetails{Title: "Lunch", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)), Reminder: new(15)}
	_, err := h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: h.cal, Href: href, ETag: "1",
		Series: model.EventSeries{UID: href, Base: &d}}, Window(syncNow, syncZone))
	h.must(err)
}

func (h *remindHarness) fires() []time.Time {
	var out []time.Time
	for _, r := range h.notifier.Pending() {
		out = append(out, r.At)
	}
	slices.SortFunc(out, time.Time.Compare)
	return out
}

func TestRemindersAreHandedToTheNotifier(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.must(h.reminders().Replan(h.ctx))
	p := h.notifier.Pending()
	if len(p) != 1 {
		t.Fatalf("pending %+v", p)
	}
	for _, r := range p {
		if r.Title != "Lunch" || !r.At.Equal(syncNow.Add(2*time.Hour-15*time.Minute)) {
			t.Errorf("%+v", r)
		}
	}

	// Handed over nearest first, whatever their ids: the system answers one at a time, and a
	// reminder handed only after it is due is never shown. The soonest is the last one kept, so its
	// id sorts after the others'.
	h.lunch("/cal/later.ics", 5)
	h.lunch("/cal/latest.ics", 6)
	h.lunch("/cal/soon.ics", 0.5)
	before := len(h.notifier.Calls())
	h.must(h.reminders().Replan(h.ctx))
	soon := ""
	for id, r := range h.notifier.Pending() {
		if r.At.Equal(syncNow.Add(30*time.Minute - 15*time.Minute)) {
			soon = id
		}
	}
	calls := h.notifier.Calls()[before:]
	if soon == "" || len(calls) == 0 || calls[0] != (fake.NotifierCall{Op: "schedule", ID: soon}) {
		t.Fatalf("the soonest reminder %q was not handed over first: %+v", soon, calls)
	}
}

// The plan's own test: an event deleted before its reminder fired takes the reminder with it; a
// reminder that has gone off is the owner's to clear, so a replan after it leaves it shown (#321).
func TestADeletedEventsReminderIsWithdrawn(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.must(h.reminders().Replan(h.ctx))
	h.must(h.store.RemoveRemoteEvents(h.ctx, h.cal, []string{"/cal/l.ics"}))
	// A daemon started again knows what an earlier one handed over.
	h.must(h.reminders().Replan(h.ctx))
	if p := h.notifier.Pending(); len(p) != 0 {
		t.Fatalf("still pending %+v", p)
	}

	h.lunch("/cal/fired.ics", 2)
	h.must(h.reminders().Replan(h.ctx))
	fired := slices.Collect(maps.Keys(h.notifier.Pending()))
	if len(fired) != 1 {
		t.Fatalf("pending %v", fired)
	}
	h.clock.advance(1)
	defer h.clock.advance(-1)
	h.must(h.reminders().Replan(h.ctx))
	for _, c := range h.notifier.Calls() {
		if c.Op == "withdraw" && c.ID == fired[0] {
			t.Fatalf("the reminder that went off was withdrawn: %+v", h.notifier.Calls())
		}
	}
	// Nor is it withdrawn later, at a replan after its event is gone.
	h.must(h.store.RemoveRemoteEvents(h.ctx, h.cal, []string{"/cal/fired.ics"}))
	h.must(h.reminders().Replan(h.ctx))
	if slices.Contains(h.notifier.Calls(), fake.NotifierCall{Op: "withdraw", ID: fired[0]}) {
		t.Fatalf("withdrawn once its event went: %+v", h.notifier.Calls())
	}
}

func TestAMovedEventsReminderMovesWithIt(t *testing.T) {
	h := withReminders(t)
	r := h.reminders()
	h.lunch("/cal/l.ics", 2)
	h.must(r.Replan(h.ctx))
	h.lunch("/cal/l.ics", 3)
	h.must(r.Replan(h.ctx))
	if got := h.fires(); len(got) != 1 || !got[0].Equal(syncNow.Add(3*time.Hour-15*time.Minute)) {
		t.Fatalf("fires %v", got)
	}
}

// A replan that changes nothing asks nothing of the system.
func TestAnUnchangedPlanIsLeftAlone(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.must(h.reminders().Replan(h.ctx))
	calls := len(h.notifier.Calls())
	h.must(h.reminders().Replan(h.ctx))
	if n := len(h.notifier.Calls()); n != calls {
		t.Fatalf("%d calls, then %d", calls, n)
	}
}

// A reminder the system refused is handed over again at the next replan; a withdrawal it refused
// is asked again too.
func TestARefusedReminderIsTriedAgain(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.notifier.Err = context.DeadlineExceeded
	if err := h.reminders().Replan(h.ctx); err == nil {
		t.Error("no error")
	}
	h.notifier.Err = nil
	h.must(h.reminders().Replan(h.ctx))
	if len(h.notifier.Pending()) != 1 {
		t.Fatal("not handed over again")
	}
	h.must(h.store.RemoveRemoteEvents(h.ctx, h.cal, []string{"/cal/l.ics"}))
	h.notifier.Err = context.DeadlineExceeded
	_ = h.reminders().Replan(h.ctx)
	h.notifier.Err = nil
	h.must(h.reminders().Replan(h.ctx))
	if p := h.notifier.Pending(); len(p) != 0 {
		t.Fatalf("still pending %+v", p)
	}
}

// CalendarSyncTests.aStalePlanFinishingLastDoesNotWin: one replan at a time, each planned from the
// store when its turn comes, so one that started earlier never finishes last with a plan the
// store has moved past.
func TestAStalePlanFinishingLastDoesNotWin(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.notifier.Before = func(op, _ string) {
		if op == "schedule" {
			once.Do(func() {
				close(held)
				<-release
			})
		}
	}
	r := h.reminders()
	first := make(chan error, 1)
	go func() { first <- r.Replan(h.ctx) }()
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	wait.Recv(t, "the first replan held at the system", held)
	h.must(h.store.RemoveRemoteEvents(h.ctx, h.cal, []string{"/cal/l.ics"}))
	second := make(chan error, 1)
	go func() { second <- r.Replan(h.ctx) }()
	wait.Until(t, "the second replan waiting its turn", func() bool { return r.turnWaiting.Load() == 1 })
	letGo()
	h.must(wait.Recv(t, "the first replan's end", first))
	h.must(wait.Recv(t, "the second replan's end", second))
	if p := h.notifier.Pending(); len(p) != 0 {
		t.Fatalf("the removed event's reminder was put back: %+v", p)
	}
}

// Without a notifier nothing is planned, and nothing fails.
func TestNoNotifierPlansNothing(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	r := NewReminders(RemindersConfig{Store: h.store, Now: h.clock.Now})
	h.must(r.Replan(h.ctx))
}

// A system that shows no notifications at all (no app bundle, or the owner said no) is no
// failure of the calendar: the replan stops at the first refusal, and nothing counts as handed.
func TestASystemWithoutNotificationsStopsTheReplanQuietly(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.lunch("/cal/m.ics", 3)
	h.notifier.Err = fmt.Errorf("%w: not an app bundle", platform.ErrNoNotifications)
	h.must(h.reminders().Replan(h.ctx))
	if n := len(h.notifier.Calls()); n != 1 {
		t.Errorf("%d calls", n)
	}
	handed, err := h.store.HandedReminders(h.ctx)
	h.must(err)
	if len(handed) != 0 {
		t.Errorf("handed %v", handed)
	}
}

// A reminder whose event was renamed (the same id, the same time) says the new title.
func TestARenamedEventsReminderSaysTheNewTitle(t *testing.T) {
	h := withReminders(t)
	r := h.reminders()
	h.lunch("/cal/l.ics", 2)
	h.must(r.Replan(h.ctx))
	start := syncNow.Add(2 * time.Hour)
	d := model.EventDetails{Title: "Brunch", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)), Reminder: new(15)}
	_, err := h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: h.cal, Href: "/cal/l.ics", ETag: "2",
		Series: model.EventSeries{UID: "/cal/l.ics", Base: &d}}, Window(syncNow, syncZone))
	h.must(err)
	h.must(r.Replan(h.ctx))
	for _, p := range h.notifier.Pending() {
		if p.Title != "Brunch" {
			t.Errorf("title %q", p.Title)
		}
	}
}

// A reminder's notification names the event it is for, so a tap opens that event.
func TestReminderCarriesEventIds(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	h.must(h.reminders().Replan(h.ctx))
	p := h.notifier.Pending()
	if len(p) != 1 {
		t.Fatalf("pending %+v", p)
	}
	for _, r := range p {
		if r.Info["account"] != string(h.account.ID) || r.Info["calendar"] != h.cal.Wire() ||
			len(r.Info["event"]) < 2 || r.Info["event"][0] != 'e' {
			t.Errorf("info %+v", r.Info)
		}
	}
}

// A reminder carries its occurrence's times and place in its info, so a phone writes them in its
// own language and clock (12 or 24 hours): the start and end in Unix seconds, an all-day one its
// day.
func TestAReminderCarriesItsTimesForThePhone(t *testing.T) {
	h := withReminders(t)
	h.lunch("/cal/l.ics", 2)
	start := syncNow.Add(2 * time.Hour)
	d := model.EventDetails{Title: "Off", Place: " Home ", Start: model.DateOnly(2026, 11, 8), End: model.DateOnly(2026, 11, 9),
		Reminder: new(15)}
	_, err := h.store.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: h.cal, Href: "/cal/o.ics", ETag: "1",
		Series: model.EventSeries{UID: "/cal/o.ics", Base: &d}}, Window(syncNow, syncZone))
	h.must(err)
	h.must(h.reminders().Replan(h.ctx))
	var timed, allDay map[string]string
	for _, r := range h.notifier.Pending() {
		if r.Title == "Lunch" {
			timed = r.Info
		} else {
			allDay = r.Info
		}
	}
	if timed["start"] != strconv.FormatInt(start.Unix(), 10) || timed["end"] != strconv.FormatInt(start.Add(time.Hour).Unix(), 10) ||
		timed["day"] != "" || timed["place"] != "" {
		t.Errorf("timed info %+v", timed)
	}
	if allDay["day"] != "2026-11-08" || allDay["place"] != "Home" {
		t.Errorf("all-day info %+v", allDay)
	}
}
