// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"github.com/outwright/outwright-engine/adapters/retry"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/store"
)

// TestCalDAVSyncAndQueue is one owner's account on a CalDAV server: events come in by sync, the
// owner's changes go out through the queue, and the trouble either side can make is met. Every step
// has a calendar of its own on the one server, so what a step leaves does not reach the next.
func TestCalDAVSyncAndQueue(t *testing.T) {
	h := withCalendars(t, true, true)
	refusal := &refusingWrites{next: http.DefaultTransport}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: h.clock.Now,
		Zone: func() *time.Location { return syncZone }, HTTP: &http.Client{Transport: refusal}})
	// rename is the owner renaming an event held by the title.
	rename := func(title, to string) model.EventID {
		t.Helper()
		held := h.event(title)
		details := held.Occurrence.Details
		details.Title = to
		h.must(h.store.UpdateEvent(h.ctx, held.ID, details, nil, model.EditScope{}))
		return held.ID
	}
	if !t.Run("the first sync brings the event calendars and what they hold", func(t *testing.T) {
		work := h.server.AddCalendar("Work", davserver.Calendar{})
		home := h.server.AddCalendar("Home", davserver.Calendar{Color: "#FF8800"})
		tasks := h.server.AddCalendar("Tasks", davserver.Calendar{Components: []string{"VTODO"}})
		h.server.PutEvent(eventText("a", "Planning", 24, ""), "a", work)
		h.server.PutEvent(eventText("b", "Dentist", 30, ""), "b", home)
		h.server.PutEvent(eventText("c", "Weekly", 2, "FREQ=WEEKLY;COUNT=3"), "c", home)
		h.server.PutEvent(eventText("t", "Not an event", 24, ""), "t", tasks)
		h.sync(s)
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
	}) {
		return
	}

	if !t.Run("the owner's change sent by a sync nobody waits for is not spaced", func(t *testing.T) {
		rename("Planning", "Planning mine")
		sent := &writes{}
		behind := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: h.clock.Now,
			Zone: func() *time.Location { return syncZone }, HTTP: &http.Client{Transport: sent}})
		h.must(behind.Sync(retry.Paced(h.ctx)))
		if sent, spaced := sent.counted(); sent == 0 || spaced != 0 {
			t.Errorf("the owner's change: %d writes, %d of them spaced", sent, spaced)
		}
		rename("Planning mine", "Planning")
		h.sync(s)
	}) {
		return
	}

	if !t.Run("a later sync applies changes and removals, and a calendar that did not change is not listed", func(t *testing.T) {
		cal := h.server.AddCalendar("Later", davserver.Calendar{})
		h.server.PutEvent(eventText("la", "Later A", 24, ""), "la", cal)
		h.server.PutEvent(eventText("lb", "Later B", 24, ""), "lb", cal)
		h.sync(s)
		if got := h.titlesIn("Later"); !slices.Equal(got, []string{"Later A", "Later B"}) {
			t.Fatalf("titles = %v", got)
		}
		h.server.PutEvent(eventText("la", "Later A moved", 48, ""), "la", cal)
		h.server.RemoveEvent("lb", cal)
		h.server.PutEvent(eventText("lc", "Later C", 24, ""), "lc", cal)
		h.sync(s)
		if got := h.titlesIn("Later"); !slices.Equal(got, []string{"Later A moved", "Later C"}) {
			t.Errorf("titles = %v", got)
		}
		if moved := h.event("Later A moved"); !moved.Occurrence.Start.Equal(syncNow.Add(48 * time.Hour)) {
			t.Errorf("start = %v", moved.Occurrence.Start)
		}
		before := len(h.server.Requests())
		h.sync(s)
		for _, r := range h.server.Requests()[before:] {
			if r.Method == "REPORT" {
				t.Errorf("unchanged calendars were listed: %s %s", r.Method, r.Path)
			}
		}
	}) {
		return
	}

	if !t.Run("an invalid token falls back to a full listing and the new token works", func(t *testing.T) {
		cal := h.server.AddCalendar("Token", davserver.Calendar{})
		h.server.PutEvent(eventText("ta", "Token A", 24, ""), "ta", cal)
		h.server.PutEvent(eventText("tb", "Token B", 24, ""), "tb", cal)
		h.sync(s)
		h.server.ForgetSyncTokens()
		h.server.PutEvent(eventText("ta", "Token A 2", 24, ""), "ta", cal)
		h.server.RemoveEvent("tb", cal)
		h.sync(s)
		if got := h.titlesIn("Token"); !slices.Equal(got, []string{"Token A 2"}) {
			t.Errorf("titles = %v", got)
		}
		asked := h.multigets()
		h.sync(s)
		if h.multigets() != asked {
			t.Error("fetched with nothing changed")
		}
	}) {
		return
	}

	if !t.Run("the window moves: a series without an occurrence in it is fetched again, and kept once it has one", func(t *testing.T) {
		// Two years ahead at noon is just past the window's end, inside it a day later.
		cal := h.server.AddCalendar("Window", davserver.Calendar{})
		hours := syncNow.AddDate(2, 0, 0).Sub(syncNow).Hours()
		h.server.PutEvent(eventText("far", "Far ahead", hours, ""), "far", cal)
		// With a rule, so that the fake lists it whatever the window.
		h.server.PutEvent(eventText("farseries", "Far series", hours, "FREQ=DAILY;COUNT=1"), "farseries", cal)
		h.sync(s)
		if got := h.titlesIn("Window"); len(got) != 0 {
			t.Fatalf("titles = %v", got)
		}
		h.clock.advance(1)
		defer h.clock.advance(-1)
		h.sync(s)
		if got := h.titlesIn("Window"); !slices.Equal(got, []string{"Far ahead", "Far series"}) {
			t.Errorf("titles = %v", got)
		}
	}) {
		return
	}

	if !t.Run("an object that cannot be read or is past the cap is refused, counted and kept out, and mended it comes in", func(t *testing.T) {
		cal := h.server.AddCalendar("Refused", davserver.Calendar{})
		var alarms []string
		for range 11 {
			alarms = append(alarms, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM")
		}
		h.server.PutEvent(eventText("loud", "Too many alarms", 24, "", alarms...), "loud", cal)
		h.server.PutEvent("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:broken\r\nRRULE:FREQ=DAILY\r\n", "broken", cal)
		h.server.PutEvent(eventText("ok", "Fine", 24, ""), "ok", cal)
		h.sync(s)
		refused := func() int {
			n, err := h.store.RefusedEventCount(h.ctx, h.calendar("Refused").ID)
			h.must(err)
			return n
		}
		if got := h.titlesIn("Refused"); !slices.Equal(got, []string{"Fine"}) || refused() != 2 {
			t.Fatalf("titles = %v, %d refused", got, refused())
		}
		asked := h.multigets()
		h.sync(s)
		if h.multigets() != asked {
			t.Error("a refused object was fetched again with nothing changed")
		}
		h.server.PutEvent(eventText("loud", "Two alarms", 24, "", alarm("-PT5M")...), "loud", cal)
		h.server.RemoveEvent("broken", cal)
		h.sync(s)
		if got := h.titlesIn("Refused"); !slices.Equal(got, []string{"Fine", "Two alarms"}) || refused() != 0 {
			t.Errorf("titles = %v, %d refused", got, refused())
		}

		// Past the 2 MiB cap the copy held stays, and the owner's delete of it is not done.
		huge := func(uid, title string) string {
			return eventText(uid, title, 24, "", "DESCRIPTION:"+strings.Repeat("a", 2_100_000))
		}
		h.server.PutEvent(huge("ok", "Fine, long"), "ok", cal)
		h.sync(s)
		if got := h.titlesIn("Refused"); !slices.Equal(got, []string{"Fine", "Two alarms"}) || refused() != 1 {
			t.Errorf("titles = %v, %d refused", got, refused())
		}
		held := h.event("Fine")
		h.must(h.store.DeleteEvent(h.ctx, held.ID, model.EditScope{}))
		h.runChanges(s)
		if _, ok := h.server.Events(cal)["ok"]; !ok || !h.eventByID(held.ID).ChangeFailed {
			t.Error("a delete of an object past the cap was done or not marked failed")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, held.ID))
	}) {
		return
	}

	if !t.Run("the owner's create, edit and delete reach the server, a create is named as the server keeps it", func(t *testing.T) {
		cal := h.server.AddCalendar("Own", davserver.Calendar{})
		h.server.PutEvent(eventText("kept", "Planning own", 24, "", "X-OTHER-APP:keep me"), "kept", cal)
		h.sync(s)
		fifteen := 15
		made, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Lunch own", Start: model.UTCTime(syncNow.Add(5 * time.Hour)),
			End: model.UTCTime(syncNow.Add(6 * time.Hour)), Reminder: &fifteen}, nil, h.calendar("Own").ID)
		h.must(err)
		h.runChanges(s)
		var created *model.EventSeries
		for _, series := range h.serverSeries(cal) {
			if series.Base != nil && series.Base.Title == "Lunch own" {
				created = &series
			}
		}
		if created == nil || !strings.HasPrefix(created.UID, "urn:uuid:") || created.Base.Reminder == nil || *created.Base.Reminder != 15 {
			t.Fatalf("created = %+v", created)
		}
		if held, ok, err := h.store.Series(h.ctx, made); err != nil || !ok || held.UID != created.UID {
			t.Errorf("held = %+v, %v, %v", held.UID, ok, err)
		}

		// An edit keeps what another app wrote, and a second edit after the send reaches its entry.
		kept := rename("Planning own", "Planning renamed")
		h.runChanges(s)
		if text := h.server.Events(cal)["kept"]; !strings.Contains(text, "X-OTHER-APP:keep me") || !strings.Contains(text, "SUMMARY:Planning renamed") {
			t.Errorf("server = %q", text)
		}
		rename("Planning renamed", "Planning again")
		h.runChanges(s)
		if text := h.server.Events(cal)["kept"]; !strings.Contains(text, "SUMMARY:Planning again") {
			t.Errorf("the second edit went elsewhere: %q", text)
		}

		// An occurrence edit goes as an override of a series that keeps its rule.
		h.server.PutEvent(eventText("w", "Standup own", 20, "FREQ=DAILY;COUNT=5"), "w", cal)
		h.sync(s)
		var standups []model.CalendarEvent
		for _, o := range h.occurrences() {
			if o.Occurrence.Details.Title == "Standup own" {
				standups = append(standups, o)
			}
		}
		if len(standups) != 5 || standups[1].Occurrence.RecurrenceID == nil {
			t.Fatalf("occurrences = %+v", standups)
		}
		second := standups[1]
		recurrence := *second.Occurrence.RecurrenceID
		details := second.Occurrence.Details
		details.Title = "Standup, later"
		h.must(h.store.UpdateEvent(h.ctx, second.ID, details, nil, model.EditScope{Occurrence: &recurrence}))
		h.runChanges(s)
		for _, series := range h.serverSeries(cal) {
			if series.UID != "w" {
				continue
			}
			if series.Rule == nil || series.Rule.Count == nil || *series.Rule.Count != 5 ||
				len(series.Overrides) != 1 || series.Overrides[0].Details.Title != "Standup, later" {
				t.Errorf("server = %+v", series)
			}
		}

		// Deleting reaches the server; a create deleted before it was sent sends nothing.
		h.must(h.store.DeleteEvent(h.ctx, kept, model.EditScope{}))
		h.must(h.store.DeleteEvent(h.ctx, made, model.EditScope{}))
		never, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Never mind", Start: model.UTCTime(syncNow),
			End: model.UTCTime(syncNow.Add(10 * time.Minute))}, nil, h.calendar("Own").ID)
		h.must(err)
		h.must(h.store.DeleteEvent(h.ctx, never, model.EditScope{}))
		h.runChanges(s)
		if _, ok := h.server.Events(cal)["kept"]; ok || h.pending() != 0 {
			t.Errorf("not deleted: %d pending", h.pending())
		}
		for _, series := range h.serverSeries(cal) {
			if series.Base != nil && (series.Base.Title == "Lunch own" || series.Base.Title == "Never mind") {
				t.Errorf("%q is on the server", series.Base.Title)
			}
		}
	}) {
		return
	}

	if !t.Run("a create whose answer was lost is not duplicated, and a retry keeps what another client changed", func(t *testing.T) {
		cal := h.server.AddCalendar("Lost", davserver.Calendar{})
		h.sync(s)
		lost := func(title string) (model.EventID, string, string) {
			details := lunch()
			details.Title = title
			made, err := h.store.CreateEvent(h.ctx, details, nil, h.calendar("Lost").ID)
			h.must(err)
			h.server.DropNextPutAnswer()
			if err := s.RunChanges(h.ctx); err == nil {
				t.Fatal("a lost answer was no error")
			}
			if h.pending() != 1 {
				t.Fatalf("%d pending", h.pending())
			}
			for name, text := range h.server.Events(cal) {
				if strings.Contains(text, "SUMMARY:"+title) {
					return made, name, text
				}
			}
			t.Fatal("the create did not land")
			return 0, "", ""
		}
		titleOnServer := func(name string) (title, place string, rule bool) {
			for _, series := range h.serverSeries(cal) {
				if strings.Contains(h.server.Events(cal)[name], "UID:"+series.UID) && series.Base != nil {
					return series.Base.Title, series.Base.Place, series.Rule != nil
				}
			}
			return "", "", false
		}

		// Another client renamed it and added a line; the owner's retry keeps both.
		made, name, text := lost("Lunch one")
		h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch one", "SUMMARY:Lunch at noon\r\nX-OTHER-APP:theirs", 1), name, cal)
		h.runChanges(s)
		if after := h.server.Events(cal)[name]; !strings.Contains(after, "X-OTHER-APP:theirs") || !strings.Contains(after, "SUMMARY:Lunch at noon") {
			t.Errorf("server = %q", after)
		}
		if h.pending() != 0 || h.eventByID(made).Occurrence.Details.Title != "Lunch at noon" {
			t.Errorf("%d pending, title %q", h.pending(), h.eventByID(made).Occurrence.Details.Title)
		}

		// The owner also edited another field: both stay; the same field is the owner's; their rule stays.
		made, name, text = lost("Lunch two")
		h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch two", "SUMMARY:Lunch two theirs\r\nRRULE:FREQ=DAILY;COUNT=3", 1), name, cal)
		edited := lunch()
		edited.Title, edited.Place = "Lunch two", "Café"
		h.must(h.store.UpdateEvent(h.ctx, made, edited, nil, model.EditScope{}))
		h.runChanges(s)
		if title, place, rule := titleOnServer(name); title != "Lunch two theirs" || place != "Café" || !rule {
			t.Errorf("server = %q, %q, rule %v", title, place, rule)
		}
		made, name, text = lost("Lunch three")
		h.server.PutEvent(strings.Replace(text, "SUMMARY:Lunch three", "SUMMARY:Lunch three theirs", 1), name, cal)
		edited = lunch()
		edited.Title = "Lunch three, mine"
		h.must(h.store.UpdateEvent(h.ctx, made, edited, nil, model.EditScope{}))
		h.runChanges(s)
		if title, _, _ := titleOnServer(name); title != "Lunch three, mine" || h.pending() != 0 {
			t.Errorf("server title %q, %d pending", title, h.pending())
		}

		// An update whose answer was lost landed: the next round takes it as done, not a conflict.
		h.server.PutEvent(eventText("a", "Update lost", 24, ""), "a", cal)
		h.sync(s)
		held := h.event("Update lost")
		mine := held.Occurrence.Details
		mine.Place = "Room 1"
		h.must(h.store.UpdateEvent(h.ctx, held.ID, mine, nil, model.EditScope{}))
		h.server.DropNextPutAnswer()
		if err := s.RunChanges(h.ctx); err == nil {
			t.Fatal("a lost answer was no error")
		}
		h.runChanges(s)
		if shown := h.eventByID(held.ID); shown.Conflict != nil || shown.ChangeFailed || shown.Occurrence.Details.Place != "Room 1" || h.pending() != 0 {
			t.Errorf("shown = %+v, %d pending", shown, h.pending())
		}
	}) {
		return
	}

	if !t.Run("a conflict keeps the owner's edit and the server's version, to apply again or discard", func(t *testing.T) {
		cal := h.server.AddCalendar("Conflicts", davserver.Calendar{})
		h.server.PutEvent(eventText("c1", "Conflict one", 24, "", "X-OTHER-APP:theirs"), "c1", cal)
		h.server.PutEvent(eventText("c2", "Conflict two", 24, ""), "c2", cal)
		h.server.PutEvent(eventText("c3", "Conflict three", 24, ""), "c3", cal)
		h.server.PutEvent(eventText("c4", "Conflict four", 24, ""), "c4", cal)
		h.sync(s)

		// The write meets a 412: nothing is written over the server's copy, both are kept.
		one := h.event("Conflict one")
		mine := one.Occurrence.Details
		mine.Place = "Room 1"
		h.must(h.store.UpdateEvent(h.ctx, one.ID, mine, nil, model.EditScope{}))
		theirs := eventText("c1", "Theirs one", 24, "", "X-OTHER-APP:theirs")
		h.server.PutEvent(theirs, "c1", cal)
		etag := h.server.ETag("c1", cal)
		h.runChanges(s)
		if h.server.Events(cal)["c1"] != theirs || h.server.ETag("c1", cal) != etag {
			t.Error("the server's copy was written over")
		}
		shown := h.eventByID(one.ID)
		if shown.Occurrence.Details.Title != "Theirs one" || shown.Conflict == nil || shown.Conflict.Kind != model.EditUpdate ||
			shown.Conflict.Details == nil || shown.Conflict.Details.Place != "Room 1" || h.pending() != 0 {
			t.Fatalf("shown = %+v, %d pending", shown, h.pending())
		}
		// Applied again, the owner's change goes over the server's version, which it now names.
		h.must(h.store.ApplyEventConflictAgain(h.ctx, one.ID))
		h.runChanges(s)
		if after := h.server.Events(cal)["c1"]; !strings.Contains(after, "LOCATION:Room 1") || !strings.Contains(after, "X-OTHER-APP:theirs") {
			t.Errorf("server = %q", after)
		}

		// An edit made while the send is in flight and meets a conflict is held with the first.
		two := h.event("Conflict two")
		first := two.Occurrence.Details
		first.Place = "Room 1"
		h.must(h.store.UpdateEvent(h.ctx, two.ID, first, nil, model.EditScope{}))
		h.server.PutEvent(eventText("c2", "Theirs two", 24, ""), "c2", cal)
		second := first
		second.Place = "Room 2"
		var edited error = errors.New("not run")
		h.server.BeforeNextPut(func() { edited = h.store.UpdateEvent(h.ctx, two.ID, second, nil, model.EditScope{}) })
		h.runChanges(s)
		h.sync(s)
		held := h.event("Theirs two")
		if edited != nil || held.ID != two.ID || held.Conflict == nil || held.Conflict.Details.Place != "Room 2" ||
			held.Conflict.Details.Title != "Conflict two" || held.Occurrence.Details.Place != "" {
			t.Errorf("edit during the send: %v, %+v", edited, held.Conflict)
		}
		h.must(h.store.DiscardEventConflict(h.ctx, two.ID))

		// A delete that meets a conflict is a failed change; discarding it brings the server's latest version.
		three := h.event("Conflict three")
		h.must(h.store.DeleteEvent(h.ctx, three.ID, model.EditScope{}))
		h.server.PutEvent(eventText("c3", "Theirs three", 24, ""), "c3", cal)
		h.sync(s)
		failed := h.event("Theirs three")
		if failed.ID != three.ID || !failed.ChangeFailed || failed.Conflict != nil {
			t.Fatalf("failed = %+v", failed)
		}
		h.server.PutEvent(eventText("c3", "Latest three", 24, ""), "c3", cal)
		h.sync(s)
		if got := h.event("Theirs three"); !got.ChangeFailed {
			t.Error("the failure was lost by a later sync")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, three.ID))
		h.sync(s)
		h.must(h.store.DeleteEvent(h.ctx, three.ID, model.EditScope{}))
		h.runChanges(s)
		if _, ok := h.server.Events(cal)["c3"]; ok {
			t.Error("the server's current version was not deletable after a discard")
		}

		// A calendar gone from the server fails the change instead of holding the queue.
		four := h.event("Conflict four")
		mine = four.Occurrence.Details
		mine.Title = "Mine four"
		h.must(h.store.UpdateEvent(h.ctx, four.ID, mine, nil, model.EditScope{}))
		h.server.RemoveCalendar(cal)
		h.sync(s)
		if !h.eventByID(four.ID).ChangeFailed || h.pending() != 0 {
			t.Errorf("not failed: %d pending", h.pending())
		}
	}) {
		return
	}

	if !t.Run("a server that is busy never fails a change, one that stays down does after hourly tries, and the queue goes on", func(t *testing.T) {
		cal := h.server.AddCalendar("Trouble", davserver.Calendar{})
		h.server.PutEvent(eventText("first", "Trouble first", 24, ""), "first", cal)
		h.server.PutEvent(eventText("second", "Trouble second", 48, ""), "second", cal)
		h.sync(s)
		// Each try runs on a clock of its own, so the time it takes does not move the rest.
		trouble := &clock{now: syncNow}
		busy := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: trouble.Now,
			Zone: func() *time.Location { return syncZone }, HTTP: &http.Client{Transport: refusal}})
		stand := func(title string) model.EventID { return h.event(title).ID }

		// 503, 429 and 408 wait and go once the server takes it, however long they last.
		id := rename("Trouble first", "Trouble mine")
		refusal.only = "first"
		for _, status := range []int{503, 429, 408} {
			refusal.status.Store(int64(status))
			for range 3 * serverAttempts {
				_ = busy.RunChanges(h.ctx)
				trouble.pass(time.Hour)
			}
			if h.eventByID(id).ChangeFailed || h.pending() != 1 {
				t.Fatalf("%d failed the change (%d pending)", status, h.pending())
			}
		}
		refusal.status.Store(0)
		h.runChanges(busy)
		if h.pending() != 0 || h.eventByID(id).ChangeFailed {
			t.Fatalf("not sent: %d pending", h.pending())
		}

		// A lasting 500 is counted once an hour and fails the change; the one behind it is sent.
		ahead, behind, path := "Trouble mine", "Trouble second", "first"
		if stand(behind) < stand(ahead) {
			ahead, behind, path = behind, ahead, "second"
		}
		refusal.only = path
		first := rename(ahead, "Mine")
		rename(behind, "Ours")
		refusal.status.Store(500)
		for range 6 * (serverAttempts - 1) {
			_ = busy.RunChanges(h.ctx)
			trouble.pass(10 * time.Minute)
			if h.eventByID(first).ChangeFailed || h.pending() != 2 {
				t.Fatalf("failed early: %d pending", h.pending())
			}
		}
		_ = busy.RunChanges(h.ctx)
		if !h.eventByID(first).ChangeFailed || h.pending() != 0 || h.event("Ours").ChangeFailed {
			t.Fatalf("a lasting 500 did not fail the change and send the next: %d pending", h.pending())
		}
		refusal.status.Store(0)
		h.must(DiscardFailedChange(h.ctx, h.store, first))
		h.sync(busy)

		// Other trouble (423) counts once in ten minutes, however many runs there are.
		locked := rename(h.titlesIn("Trouble")[0], "Locked")
		refusal.only = ""
		refusal.status.Store(423)
		for range 3 * serverAttempts {
			_ = busy.RunChanges(h.ctx)
			trouble.pass(time.Second)
		}
		for try := 2; try < serverAttempts; try++ {
			trouble.pass(10 * time.Minute)
			_ = busy.RunChanges(h.ctx)
			if h.eventByID(locked).ChangeFailed {
				t.Fatalf("failed at try %d", try)
			}
		}
		trouble.pass(10 * time.Minute)
		_ = busy.RunChanges(h.ctx)
		if !h.eventByID(locked).ChangeFailed || h.pending() != 0 {
			t.Fatalf("not failed after its tries: %d pending", h.pending())
		}
		refusal.status.Store(0)
	}) {
		return
	}

	if !t.Run("a refused CalDAV token is renewed once, a second refusal needs a sign-in", func(t *testing.T) {
		h.server.AddCalendar("Token renewal", davserver.Calendar{})
		tokens := h.withTokens()
		h.must(h.syncer().Sync(h.ctx))
		h.server.AcceptToken("fresh-access")
		tokens.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600))
		before := tokens.Requests()
		if err := h.syncer().Sync(h.ctx); err != nil || tokens.Requests()-before != 1 {
			t.Fatalf("err = %v, %d renewals", err, tokens.Requests()-before)
		}

		// Refused again after the renewal (an account of its own: the first one holds a renewed token).
		again := withCalendars(t, true, true)
		again.server.AddCalendar("Token renewal", davserver.Calendar{})
		tokens = again.withTokens()
		again.must(again.syncer().Sync(again.ctx))
		again.server.AcceptToken("a token never issued")
		tokens.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600))
		before = tokens.Requests()
		err := again.syncer().Sync(again.ctx)
		if failure.Of(err) != model.FailureSignIn || tokens.Requests()-before != 1 {
			t.Fatalf("err = %v (%s), %d renewals", err, failure.Of(err), tokens.Requests()-before)
		}
	}) {
		return
	}

	t.Run("an account the owner turned CalDAV off for syncs nothing, and a restored store brings the calendar back", func(t *testing.T) {
		off := withCalendars(t, true, false)
		cal := off.server.AddCalendar("Work", davserver.Calendar{})
		off.server.PutEvent(eventText("a", "Planning", 24, ""), "a", cal)
		off.sync(off.syncer())
		off.runChanges(off.syncer())
		if n := len(off.server.Requests()); n != 0 {
			t.Errorf("%d requests", n)
		}
		if all, err := off.store.Calendars(off.ctx, off.account.ID); err != nil || len(all) != 0 {
			t.Errorf("calendars = %+v, %v", all, err)
		}

		// A discard on a store restored from a backup brings the server's event back from what it kept.
		st, err := store.Open(t.TempDir() + "/outwright.db")
		h.must(err)
		defer st.Close()
		account := off.account
		account.CalDAV = "https://dav.example.org/"
		h.must(st.SaveAccount(h.ctx, account))
		h.must(st.ReplaceCalendars(h.ctx, account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Calendar"}}))
		cals, err := st.Calendars(h.ctx, account.ID)
		h.must(err)
		object := []byte(icsText(weekly))
		series, err := EventFrom(object)
		h.must(err)
		window := store.Window{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), Zone: syncZone}
		_, err = st.UpsertRemoteEvent(h.ctx, store.RemoteEvent{Calendar: cals[0].ID, Href: "/cal/w.ics", ETag: "e1", ICS: object, Series: series}, window)
		h.must(err)
		all, err := st.Occurrences(h.ctx, window.From, window.To, nil)
		h.must(err)
		if len(all) == 0 {
			t.Fatal("no occurrences")
		}
		changed := *series.Base
		changed.Title = "The owner's"
		h.must(st.UpdateEvent(h.ctx, all[0].ID, changed, series.Rule, model.EditScope{}))
		h.must(DiscardFailedChange(h.ctx, st, all[0].ID))
		held, ok, err := st.Series(h.ctx, all[0].ID)
		h.must(err)
		if !ok || held.Base == nil || held.Base.Title != "Standup" {
			t.Errorf("series: %+v", held.Base)
		}
	})

}
