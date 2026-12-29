// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// A calendar as the owner uses it: events and series laid out in a window, the owner's edits queued
// and shown at once, and what the server answers: a new version, a conflict, a failure.
func TestACalendarInUse(t *testing.T) {
	f := newCalFixture(t, false)

	if !t.Run("an event and a series are laid out in the window, in the phone's zone, all-day first", func(t *testing.T) {
		if !f.remote("/cal/work/a.ics", recurring("u1", meeting("Weekly")), "") {
			t.Fatal("not kept")
		}
		found := f.all()
		if len(found) != 4 || !found[0].IsSeries || found[0].CalendarID != f.cal.ID {
			t.Fatalf("%d occurrences: %+v", len(found), found)
		}
		old := model.EventDetails{Title: "Old", Start: model.UTCTime(utc(2020, 1, 1, 9)), End: model.UTCTime(utc(2020, 1, 1, 10))}
		f.remote("/cal/work/old.ics", single("old", old), "")
		if _, held := f.etags()["/cal/work/old.ics"]; held || slices.Contains(titles(f.all()), "Old") {
			t.Fatal("an event outside the window is kept")
		}
		allDay := model.EventDetails{Title: "All", Start: model.DateOnly(2026, 12, 10), End: model.DateOnly(2026, 12, 11)}
		f.remote("/cal/work/c.ics", single("c", allDay), "")
		f.remote("/cal/work/d.ics", single("d", ev{title: "Early", hour: 8, day: 10}.details()), "")
		if got := titles(f.all()); got[0] != "All" || got[1] != "Early" {
			t.Fatalf("order %v", got)
		}
		floating := model.EventDetails{Title: "Standup", Start: model.Floating(model.CivilTime{Year: 2026, Month: 12, Day: 14, Hour: 9}),
			End: model.Floating(model.CivilTime{Year: 2026, Month: 12, Day: 14, Hour: 10})}
		f.remote("/cal/work/e.ics", single("e", floating), "")
		stand := f.titled("Standup")
		if !stand.Occurrence.Start.Equal(utc(2026, 12, 14, 9)) {
			t.Fatalf("not laid out in UTC: %v", stand.Occurrence.Start)
		}
		f.must(f.s.ReexpandAll(ctx, Window{From: calWindow.From, To: calWindow.To, Zone: stockholm}, 20_261_107))
		if got := f.titled("Standup").Occurrence.Start; !got.Equal(utc(2026, 12, 14, 8)) {
			t.Fatalf("after a zone change %v", got)
		}
	}) {
		return
	}

	if !t.Run("a window is listed, searched, and the day an all-day event covers is its own", func(t *testing.T) {
		w := Window{From: calWindow.From, To: calWindow.To, Zone: stockholm}
		day := func(d int) model.EventTime { return model.DateOnly(2026, 12, d) }
		f.remoteIn(f.cal.ID, "/cal/work/xmas.ics", single("xmas", model.EventDetails{Title: "Eve", Start: day(24), End: day(25)}), "", w)
		between := func(from, to int) []string {
			found, err := f.s.Occurrences(ctx, time.Date(2026, 12, from, 0, 0, 0, 0, stockholm), time.Date(2026, 12, to, 0, 0, 0, 0, stockholm), nil)
			f.must(err)
			return titles(found)
		}
		if got := between(24, 25); !slices.Contains(got, "Eve") {
			t.Fatalf("24th: %v", got)
		}
		if got := between(25, 26); len(got) != 0 {
			t.Fatalf("25th: %v", got)
		}
		f.remote("/cal/work/b.ics", single("b", meeting("Styrelsemöte")), "")
		hits, err := f.s.SearchEvents(ctx, "styrelsemöte", calWindow.From, 10)
		f.must(err)
		if len(hits) != 1 || hits[0].Occurrence.Details.Title != "Styrelsemöte" {
			t.Fatalf("found %+v", hits)
		}
	}) {
		return
	}

	if !t.Run("the owner's edits are queued and shown at once: an event, a series, an occurrence and an override", func(t *testing.T) {
		id, err := f.s.CreateEvent(ctx, meeting("Lunch"), nil, f.cal.ID)
		f.must(err)
		if shown := f.titled("Lunch"); shown.ID != id || !shown.IsEditable {
			t.Fatalf("shown %+v", shown)
		}
		f.must(f.s.UpdateEvent(ctx, id, meeting("Late lunch"), nil, wholeEvent))
		var mine PendingEventChange
		for _, p := range f.pendingEvents() {
			if p.Event == id {
				mine = p
			}
		}
		if len(mine.Edits) != 2 || mine.Edits[0].Kind != model.EditCreate || mine.Edits[1].Kind != model.EditUpdate {
			t.Fatalf("create then update stay in order: %+v", mine)
		}
		f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
		for _, p := range f.pendingEvents() {
			if p.Event == id && (len(p.Edits) != 1 || !isEventDelete(p.Edits[0])) {
				t.Fatalf("a create then delete stays queued as a delete: %+v", p)
			}
		}
		series := f.titled("Weekly").ID
		f.must(f.s.UpdateEvent(ctx, series, ev{title: "Special", day: 17}.details(), weekly(), occurrenceOf(utc(2026, 12, 17, 9))))
		if s, _ := f.series(series); len(s.Overrides) != 1 || slices.Index(titles(f.all()), "Special") < 0 {
			t.Fatal("no override")
		}
		second := model.UTCTime(utc(2026, 12, 24, 9))
		f.must(f.s.DeleteEvent(ctx, series, model.EditScope{Occurrence: &second}))
		if s, _ := f.series(series); !slices.Equal(s.ExDates, []model.EventTime{second}) {
			t.Fatalf("exdates %v", s.ExDates)
		}
		// Moving the series drops what it overrode; renaming it keeps them.
		f.must(f.s.UpdateEvent(ctx, series, ev{title: "Weekly renamed"}.details(), weekly(), wholeEvent))
		if s, _ := f.series(series); len(s.Overrides) != 1 {
			t.Fatalf("a rename dropped the overrides: %d", len(s.Overrides))
		}
		f.must(f.s.UpdateEvent(ctx, series, ev{title: "Weekly moved", hour: 14}.details(), weekly(), wholeEvent))
		if s, _ := f.series(series); len(s.Overrides) != 0 || len(s.ExDates) != 0 {
			t.Fatal("moving the series kept its overrides")
		}
	}) {
		return
	}

	if !t.Run("the server's answer settles a revision, and an edit made meanwhile stays queued", func(t *testing.T) {
		f.remote("/cal/work/s.ics", single("s", meeting("Settle")), "")
		id := f.titled("Settle").ID
		f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
		sent := f.firstPendingOf(id)
		f.must(f.s.UpdateEvent(ctx, id, meeting("Second"), nil, wholeEvent))
		f.done(id, sent.Revision, "/cal/work/s.ics", "e2", single("s", meeting("First")))
		left := f.firstPendingOf(id)
		if left.ETag != "e2" || left.Revision <= sent.Revision || len(left.Edits) != 1 || f.titled("Second").ID != id {
			t.Fatalf("left %+v", left)
		}
		f.done(id, left.Revision, "/cal/work/s.ics", "e3", single("s", meeting("Second")))
		if f.hasPending(id) {
			t.Fatal("still queued")
		}
		f.must(f.s.UpdateEvent(ctx, id, meeting("Queued"), nil, wholeEvent))
		if f.remote("/cal/work/s.ics", single("s", meeting("Theirs")), "e4") {
			t.Fatal("the server's copy was taken over a queued change")
		}
	}) {
		return
	}

	if !t.Run("a conflict keeps both versions, and is applied again, discarded, or held", func(t *testing.T) {
		f.remote("/cal/work/c1.ics", single("c1", meeting("Conf")), "")
		id := f.titled("Conf").ID
		f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
		f.conflicted(id, single("c1", meeting("Theirs")))
		shown := f.titled("Theirs")
		if shown.Conflict == nil || shown.Conflict.Details.Title != "Mine" || shown.ConflictChanges != 1 || f.hasPending(id) {
			t.Fatalf("shown %+v", shown)
		}
		f.must(f.s.ApplyEventConflictAgain(ctx, id))
		if f.titled("Mine").Conflict != nil || f.firstPendingOf(id).ETag != "e9" {
			t.Fatal("applying again did not queue an update")
		}
		f.conflicted(id, single("c1", meeting("Theirs")))
		f.must(f.s.DiscardEventConflict(ctx, id))
		if got := f.titled("Theirs"); got.Conflict != nil || f.hasPending(id) {
			t.Fatalf("discarded %+v", got)
		}
		// An invitation from another organizer cannot be applied again.
		f.must(f.s.UpdateEvent(ctx, id, meeting("Mine again"), nil, wholeEvent))
		f.conflicted(id, single("c1", ev{title: "Boss", organizer: "boss@example.org"}.details()))
		expectError(t, f.s.ApplyEventConflictAgain(ctx, id), ErrReadOnly)
		if f.titled("Boss").Conflict == nil {
			t.Fatal("the conflict is not held")
		}
		old := model.EventDetails{Title: "Old", Start: model.UTCTime(utc(2020, 1, 1, 9)), End: model.UTCTime(utc(2020, 1, 1, 10))}
		if f.remote("/cal/work/c1.ics", single("c1", old), "e10") {
			t.Fatal("the server's copy was taken over a held conflict")
		}
		server := single("c1", meeting("Theirs"))
		f.must(f.s.RestoreEventServerVersion(ctx, id, &server))
		// A conflict met by a delete is a failed change until discarded.
		f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
		f.conflicted(id, single("c1", meeting("Boss again")))
		if got := f.titled("Boss again"); !got.ChangeFailed || got.Conflict != nil || f.hasPending(id) {
			t.Fatalf("a delete met by a conflict: %+v", got)
		}
	}) {
		return
	}

	if !t.Run("a failed change marks the event and discarding it restores the server's version", func(t *testing.T) {
		f.remote("/cal/work/f.ics", single("f", meeting("Fail")), "")
		id := f.titled("Fail").ID
		f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
		sent := f.firstPendingOf(id)
		for want := 1; want <= 2; want++ {
			if n, err := f.s.EventChangeAttempted(ctx, id, sent.Revision, "", time.Unix(int64(want)*600, 0), 10*time.Minute); err != nil || n != want {
				t.Fatalf("attempts %d %v", n, err)
			}
		}
		f.must(f.s.EventChangeFailed(ctx, id, sent.Revision))
		if f.hasPending(id) || !f.titled("Mine").ChangeFailed {
			t.Fatal("not marked failed")
		}
		server := single("f", meeting("Fail"))
		f.must(f.s.RestoreEventServerVersion(ctx, id, &server))
		if got := f.titled("Fail"); got.ChangeFailed {
			t.Fatalf("discarded %+v", got)
		}
	}) {
		return
	}

	t.Run("a removed calendar keeps events with queued changes, and an account without calendars takes no edits", func(t *testing.T) {
		f.remote("/cal/work/q.ics", single("q", ev{title: "Queued", day: 11}.details()), "")
		f.must(f.s.UpdateEvent(ctx, f.titled("Queued").ID, meeting("Queued 2"), nil, wholeEvent))
		dav := f.account.CalDAV
		f.account.CalDAV = ""
		f.must(f.s.SaveAccount(ctx, f.account))
		_, err := f.s.CreateEvent(ctx, meeting(""), nil, f.cal.ID)
		expectError(t, err, ErrNoCalDAV)
		f.account.CalDAV = dav
		f.must(f.s.SaveAccount(ctx, f.account))
		f.must(f.s.ReplaceCalendars(ctx, f.account.ID, nil))
		if cals, _ := f.s.Calendars(ctx, f.account.ID); len(cals) != 0 {
			t.Fatal("the calendar is still listed")
		}
		if left := f.all(); len(left) == 0 || !left[0].ChangeFailed || left[0].Occurrence.Details.Title != "Queued 2" {
			t.Fatalf("left %v", titles(left))
		}
		f.must(f.s.ClearCalendars(ctx, f.account.ID))
		if cals, _ := f.s.AllCalendars(ctx); len(cals) != 0 || len(f.all()) != 0 {
			t.Fatal("something is left")
		}
		var n int
		f.must(f.s.db.QueryRowContext(ctx, `SELECT count(*) FROM occurrence_fts`).Scan(&n))
		if n != 0 {
			t.Fatalf("%d search entries left", n)
		}
	})
}

// firstPendingOf is the event's queued change, failing the test when it has none.
func (f *calFixture) firstPendingOf(id model.EventID) PendingEventChange {
	f.t.Helper()
	for _, p := range f.pendingEvents() {
		if p.Event == id {
			return p
		}
	}
	f.t.Fatalf("nothing queued for event %d", id)
	return PendingEventChange{}
}

// hasPending is whether the event has a queued change.
func (f *calFixture) hasPending(id model.EventID) bool {
	f.t.Helper()
	for _, p := range f.pendingEvents() {
		if p.Event == id {
			return true
		}
	}
	return false
}
