// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

func utc(year, month, day, hour int) time.Time {
	return time.Date(year, time.Month(month), day, hour, 0, 0, 0, time.UTC)
}

var (
	calWindow = Window{From: utc(2026, 12, 1, 0), To: utc(2027, 2, 1, 0), Zone: time.UTC}
	stockholm = mustZone("Europe/Stockholm")
)

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func ptr[T any](v T) *T { return &v }

// ev is an event's details, the zero fields defaulted: "Meeting" on 10 December 2026 at 9 for an hour.
type ev struct {
	title, organizer string
	day, hour        int
	attendees        []model.Attendee
	status           model.EventStatus
	sequence         int
	reminder         *int
}

func (e ev) details() model.EventDetails {
	if e.title == "" {
		e.title = "Meeting"
	}
	if e.day == 0 {
		e.day = 10
	}
	if e.hour == 0 {
		e.hour = 9
	}
	return model.EventDetails{
		Title: e.title, Start: model.UTCTime(utc(2026, 12, e.day, e.hour)), End: model.UTCTime(utc(2026, 12, e.day, e.hour+1)),
		Attendees: e.attendees, Organizer: e.organizer, Status: e.status, Sequence: e.sequence, Reminder: e.reminder,
	}
}

func meeting(title string) model.EventDetails { return ev{title: title}.details() }

func weekly() *model.RecurrenceRule {
	return &model.RecurrenceRule{Freq: model.Weekly, Interval: 1, Count: ptr(4)}
}

func single(uid string, d model.EventDetails) model.EventSeries {
	return model.EventSeries{UID: uid, Base: &d}
}

func recurring(uid string, d model.EventDetails) model.EventSeries {
	return model.EventSeries{UID: uid, Base: &d, Rule: weekly()}
}

func at(t time.Time) *model.EventTime { return ptr(model.UTCTime(t)) }

var wholeEvent = model.EditScope{}

func occurrenceOf(t time.Time) model.EditScope { return model.EditScope{Occurrence: at(t)} }

// calFixture is a store with one CalDAV account and its calendar "Work".
type calFixture struct {
	*fixture
	cal model.CalendarInfo
}

func newCalFixture(t *testing.T, readOnly bool) *calFixture {
	t.Helper()
	f := newFixture(t)
	f.account.CalDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/cal/work/", Name: "Work", IsReadOnly: readOnly}}))
	cals, err := f.s.Calendars(ctx, f.account.ID)
	f.must(err)
	if len(cals) != 1 {
		t.Fatalf("calendars %v", cals)
	}
	return &calFixture{fixture: f, cal: cals[0]}
}

func (f *calFixture) remoteIn(cal model.CalendarID, href string, series model.EventSeries, etag string, w Window) bool {
	f.t.Helper()
	if etag == "" {
		etag = "e1"
	}
	kept, err := f.s.UpsertRemoteEvent(ctx, RemoteEvent{Calendar: cal, Href: href, ETag: etag, ICS: []byte("BEGIN:VCALENDAR"), Series: series}, w)
	f.must(err)
	return kept
}

func (f *calFixture) remote(href string, series model.EventSeries, etag string) bool {
	f.t.Helper()
	return f.remoteIn(f.cal.ID, href, series, etag, calWindow)
}

func (f *calFixture) all() []model.CalendarEvent {
	f.t.Helper()
	found, err := f.s.Occurrences(ctx, calWindow.From, calWindow.To, nil)
	f.must(err)
	return found
}

func (f *calFixture) theEvent() model.CalendarEvent {
	f.t.Helper()
	all := f.all()
	if len(all) == 0 {
		f.t.Fatal("no event")
	}
	return all[0]
}

func (f *calFixture) titled(title string) model.CalendarEvent {
	f.t.Helper()
	for _, e := range f.all() {
		if e.Occurrence.Details.Title == title {
			return e
		}
	}
	f.t.Fatalf("no event %q", title)
	return model.CalendarEvent{}
}

func (f *calFixture) pendingEvents() []PendingEventChange {
	f.t.Helper()
	p, err := f.s.PendingEventChanges(ctx, f.account.ID)
	f.must(err)
	return p
}

func (f *calFixture) firstPending() PendingEventChange {
	f.t.Helper()
	p := f.pendingEvents()
	if len(p) == 0 {
		f.t.Fatal("nothing queued")
	}
	return p[0]
}

func (f *calFixture) series(id model.EventID) (model.EventSeries, bool) {
	f.t.Helper()
	s, ok, err := f.s.Series(ctx, id)
	f.must(err)
	return s, ok
}

func (f *calFixture) etags() map[string]string {
	f.t.Helper()
	tags, err := f.s.RemoteEventETags(ctx, f.cal.ID)
	f.must(err)
	return tags
}

func (f *calFixture) starts(id model.EventID) []time.Time {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(ctx, `SELECT start_utc FROM occurrence WHERE event = ? ORDER BY start_utc`, int64(id))
	f.must(err)
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var s int64
		f.must(rows.Scan(&s))
		out = append(out, time.Unix(s, 0).UTC())
	}
	return out
}

func (f *calFixture) done(id model.EventID, revision int, href, etag string, series model.EventSeries) {
	f.t.Helper()
	f.must(f.s.EventChangeDone(ctx, id, EventDone{Revision: revision, Href: href, ETag: etag, ICS: []byte("x"), Series: series}))
}

func (f *calFixture) conflicted(id model.EventID, series model.EventSeries) {
	f.t.Helper()
	f.must(f.s.EventChangeConflicted(ctx, id, ServerEvent{ETag: "e9", ICS: []byte("s"), Series: series}))
}

func titles(events []model.CalendarEvent) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Occurrence.Details.Title)
	}
	return out
}

func expectError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func isEventDelete(e model.EventEdit) bool {
	return e.Kind == model.EditDelete && e.Scope.Occurrence == nil
}

func TestAnAccountKeepsItsCalDAVFieldsAcrossASave(t *testing.T) {
	f := newFixture(t)
	a := f.account
	a.CalDAV, a.CalDAVUnconfirmed, a.CalDAVOff = "https://dav.example.org/", "https://other.example.net/", true
	f.must(f.s.SaveAccount(ctx, a))
	read, err := f.s.Account(ctx, a.ID)
	f.must(err)
	if read.CalDAV != a.CalDAV || read.CalDAVUnconfirmed != a.CalDAVUnconfirmed || !read.CalDAVOff {
		t.Fatalf("read %+v", read)
	}
}

func TestACalendarsPaletteColourIsStable(t *testing.T) {
	var colours []int
	account := makeAccount("Anna", "anna@example.org", 0)
	account.CalDAV = "https://dav.example.org/"
	for range 2 {
		f := newFixture(t)
		f.must(f.s.SaveAccount(ctx, account))
		f.must(f.s.ReplaceCalendars(ctx, account.ID, []CalendarListing{{Href: "/c/", Name: "C"}}))
		cals, err := f.s.Calendars(ctx, account.ID)
		f.must(err)
		colours = append(colours, cals[0].Color)
	}
	if colours[0] != colours[1] || colours[0] != model.PaletteColor(account.ID, "/c/") || colours[0] < 0 || colours[0] > 0xFFFFFF {
		t.Fatalf("colours %x", colours)
	}
}

func TestAnUpsertLaysOutTheOccurrencesInTheWindow(t *testing.T) {
	f := newCalFixture(t, false)
	if !f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "") {
		t.Fatal("not kept")
	}
	found := f.all()
	if len(found) != 4 {
		t.Fatalf("%d occurrences", len(found))
	}
	for _, e := range found {
		if !e.IsSeries || e.CalendarID != f.cal.ID || e.ID != found[0].ID {
			t.Fatalf("occurrence %+v", e)
		}
	}
	if !reflect.DeepEqual(f.etags(), map[string]string{"/cal/work/a.ics": "e1"}) {
		t.Fatalf("etags %v", f.etags())
	}
}

func TestAnObjectOutsideTheWindowIsNotKept(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "")
	old := model.EventDetails{Title: "Old", Start: model.UTCTime(utc(2020, 1, 1, 9)), End: model.UTCTime(utc(2020, 1, 1, 10))}
	f.remote("/cal/work/a.ics", single("u1", old), "e2")
	if len(f.all()) != 0 || len(f.etags()) != 0 {
		t.Fatal("an event outside the window is kept")
	}
}

func TestOccurrencesByRangeTakeAllDayDays(t *testing.T) {
	f := newCalFixture(t, false)
	day := func(d int) model.EventTime { return model.DateOnly(2026, 12, d) }
	w := Window{From: calWindow.From, To: calWindow.To, Zone: stockholm}
	f.remoteIn(f.cal.ID, "/cal/work/a.ics", single("a", model.EventDetails{Title: "Eve", Start: day(24), End: day(25)}), "", w)
	f.remoteIn(f.cal.ID, "/cal/work/b.ics", single("b", model.EventDetails{Title: "Day", Start: day(25), End: day(26)}), "", w)
	f.remoteIn(f.cal.ID, "/cal/work/c.ics", single("c", model.EventDetails{Title: "Two", Start: day(24), End: day(26)}), "", w)
	between := func(from, to int) []string {
		found, err := f.s.Occurrences(ctx, time.Date(2026, 12, from, 0, 0, 0, 0, stockholm), time.Date(2026, 12, to, 0, 0, 0, 0, stockholm), nil)
		f.must(err)
		out := titles(found)
		slices.Sort(out)
		return out
	}
	if got := between(25, 26); !slices.Equal(got, []string{"Day", "Two"}) {
		t.Fatalf("25th: %v", got)
	}
	if got := between(24, 25); !slices.Equal(got, []string{"Eve", "Two"}) {
		t.Fatalf("24th: %v", got)
	}
	if got := between(26, 27); len(got) != 0 {
		t.Fatalf("26th: %v", got)
	}
}

func TestAllDayComesFirstThenByStart(t *testing.T) {
	f := newCalFixture(t, false)
	allDay := model.EventDetails{Title: "All", Start: model.DateOnly(2026, 12, 10), End: model.DateOnly(2026, 12, 11)}
	f.remote("/cal/work/a.ics", single("a", ev{title: "Late", hour: 15}.details()), "")
	f.remote("/cal/work/b.ics", single("b", ev{title: "Early", hour: 8}.details()), "")
	f.remote("/cal/work/c.ics", single("c", allDay), "")
	if got := titles(f.all()); !slices.Equal(got, []string{"All", "Early", "Late"}) {
		t.Fatalf("order %v", got)
	}
}

func TestAnOwnersEditIsQueuedAndShownAtOnce(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting("Lunch"), nil, f.cal.ID)
	f.must(err)
	shown := f.theEvent()
	if shown.ID != id || !shown.IsEditable || shown.Occurrence.Details.Title != "Lunch" {
		t.Fatalf("shown %+v", shown)
	}
	if p := f.pendingEvents(); len(p) != 1 || p[0].Edits[0].Kind != model.EditCreate {
		t.Fatalf("queued %+v", p)
	}
	f.must(f.s.UpdateEvent(ctx, id, meeting("Late lunch"), nil, wholeEvent))
	p := f.pendingEvents()
	if len(p) != 1 || len(p[0].Edits) != 2 || p[0].Edits[0].Kind != model.EditCreate || p[0].Edits[1].Kind != model.EditUpdate {
		t.Fatalf("create then update stay in order: %+v", p)
	}
	if f.theEvent().Occurrence.Details.Title != "Late lunch" {
		t.Fatal("the update is not shown")
	}
}

func overridden(title string, moved model.EventDetails) model.EventSeries {
	s := recurring("u1", meeting(title))
	s.Overrides = []model.EventOverride{{RecurrenceID: model.UTCTime(utc(2026, 12, 17, 9)), Details: moved}}
	return s
}

func TestMovingTheSeriesDropsItsOverrides(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", overridden("", ev{title: "Moved", day: 17, hour: 11}.details()), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, ev{hour: 10}.details(), weekly(), wholeEvent))
	if s, _ := f.series(id); len(s.Overrides) != 0 {
		t.Fatal("the overrides stayed")
	}
}

func TestRenamingTheSeriesKeepsItsOverrides(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", overridden("", ev{title: "Moved", day: 17, hour: 11}.details()), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Renamed"), weekly(), wholeEvent))
	if s, _ := f.series(id); len(s.Overrides) != 1 {
		t.Fatal("the override went")
	}
	got := titles(f.all())
	if !slices.Contains(got, "Moved") || !slices.Contains(got, "Renamed") {
		t.Fatalf("titles %v", got)
	}
}

func TestAnOccurrencesUpdateAddsAnOverride(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, ev{title: "Special", day: 17}.details(), weekly(), occurrenceOf(utc(2026, 12, 17, 9))))
	if s, _ := f.series(id); len(s.Overrides) != 1 {
		t.Fatal("no override")
	}
	all := f.all()
	if len(all) != 4 || slices.Index(titles(all), "Special") < 0 {
		t.Fatalf("titles %v", titles(all))
	}
	last := f.firstPending().Edits
	if e := last[len(last)-1]; e.Kind != model.EditUpdate || e.Scope.Occurrence == nil {
		t.Fatalf("not an occurrence update: %+v", e)
	}
}

func TestAnOccurrencesDeleteAddsAnExdate(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "")
	id := f.theEvent().ID
	second := model.UTCTime(utc(2026, 12, 17, 9))
	f.must(f.s.DeleteEvent(ctx, id, model.EditScope{Occurrence: &second}))
	if s, _ := f.series(id); !slices.Equal(s.ExDates, []model.EventTime{second}) {
		t.Fatalf("exdates %v", s.ExDates)
	}
	if len(f.all()) != 3 {
		t.Fatal("the occurrence is still shown")
	}
	last := f.firstPending().Edits
	if e := last[len(last)-1]; e.Kind != model.EditDelete || e.Scope.Occurrence == nil {
		t.Fatalf("not an occurrence delete: %+v", e)
	}
}

func TestDeletingTheEventHidesItAndQueuesTheDelete(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	if len(f.all()) != 0 {
		t.Fatal("still shown")
	}
	p := f.firstPending()
	if len(p.Edits) != 1 || !isEventDelete(p.Edits[0]) || p.Href != "/cal/work/a.ics" {
		t.Fatalf("queued %+v", p)
	}
	f.done(id, p.Revision, "/cal/work/a.ics", "", single("u1", meeting("")))
	if _, ok := f.series(id); ok {
		t.Fatal("the deleted event is still held")
	}
}

func TestACreateThenDeleteStaysQueuedAsADelete(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting(""), nil, f.cal.ID)
	f.must(err)
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	p := f.firstPending()
	if len(p.Edits) != 1 || !isEventDelete(p.Edits[0]) || p.Href != "" || len(f.all()) != 0 {
		t.Fatalf("queued %+v", p)
	}
	if n, err := f.s.PendingEventChangeCount(ctx, f.account.ID); err != nil || n != 1 {
		t.Fatalf("count %d %v", n, err)
	}
	expectError(t, f.s.SetEventCreateTarget(ctx, id, "/cal/work/x.ics", nil), ErrNoSuchEvent)
	if _, _, ok, _ := f.s.EventCreateTarget(ctx, id); ok {
		t.Fatal("a deleted create has a target")
	}
}

func TestACreateAnOccurrencesUpdateAndAnOccurrencesDeleteAreThreeEdits(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting(""), weekly(), f.cal.ID)
	f.must(err)
	special := ev{title: "Special", day: 17}.details()
	f.must(f.s.UpdateEvent(ctx, id, special, weekly(), occurrenceOf(utc(2026, 12, 17, 9))))
	f.must(f.s.DeleteEvent(ctx, id, occurrenceOf(utc(2026, 12, 24, 9))))
	edits := f.firstPending().Edits
	if len(edits) != 3 || edits[0].Kind != model.EditCreate || !reflect.DeepEqual(*edits[0].Details, meeting("")) {
		t.Fatalf("edits %+v", edits)
	}
	if edits[1].Kind != model.EditUpdate || !reflect.DeepEqual(*edits[1].Details, special) || *edits[1].Scope.Occurrence != model.UTCTime(utc(2026, 12, 17, 9)) {
		t.Fatalf("second %+v", edits[1])
	}
	if edits[2].Kind != model.EditDelete || *edits[2].Scope.Occurrence != model.UTCTime(utc(2026, 12, 24, 9)) {
		t.Fatalf("third %+v", edits[2])
	}
	s, _ := f.series(id)
	if len(s.Overrides) != 1 || !slices.Equal(s.ExDates, []model.EventTime{model.UTCTime(utc(2026, 12, 24, 9))}) {
		t.Fatalf("series %+v", s)
	}
}

func TestASeriesUpdateThenAnOccurrencesUpdateAreTwoEdits(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Renamed"), weekly(), wholeEvent))
	f.must(f.s.UpdateEvent(ctx, id, ev{title: "One", day: 17}.details(), weekly(), occurrenceOf(utc(2026, 12, 17, 9))))
	edits := f.firstPending().Edits
	if len(edits) != 2 || edits[0].Scope.Occurrence != nil || edits[1].Scope.Occurrence == nil {
		t.Fatalf("order lost: %+v", edits)
	}
}

func TestMovingTheSeriesDropsExdatesAndLaysOutEveryRow(t *testing.T) {
	f := newCalFixture(t, false)
	s := recurring("u1", meeting(""))
	s.ExDates = []model.EventTime{model.UTCTime(utc(2026, 12, 17, 9))}
	f.remote("/cal/work/a.ics", s, "")
	id := f.theEvent().ID
	if len(f.starts(id)) != 3 {
		t.Fatal("the exdate is laid out")
	}
	f.must(f.s.UpdateEvent(ctx, id, ev{hour: 10}.details(), weekly(), wholeEvent))
	if got, _ := f.series(id); len(got.ExDates) != 0 {
		t.Fatal("the exdates stayed")
	}
	want := []time.Time{utc(2026, 12, 10, 10), utc(2026, 12, 17, 10), utc(2026, 12, 24, 10), utc(2026, 12, 31, 10)}
	if got := f.starts(id); !slices.Equal(got, want) {
		t.Fatalf("starts %v", got)
	}
}

func TestAnOverrideWithAnotherOrganizerKeepsTheSeriesEditable(t *testing.T) {
	f := newCalFixture(t, false)
	s := overridden("", ev{title: "Theirs", day: 17, organizer: "boss@example.org"}.details())
	s.Base.Organizer = "anna@example.org"
	f.remote("/cal/work/a.ics", s, "")
	shown := f.all()
	if len(shown) != 4 {
		t.Fatalf("%d shown", len(shown))
	}
	for _, e := range shown {
		if !e.IsEditable {
			t.Fatal("an occurrence is not editable")
		}
	}
	f.must(f.s.UpdateEvent(ctx, shown[0].ID, ev{title: "All", organizer: "anna@example.org"}.details(), weekly(), wholeEvent))
}

func TestAnOverridesOnlySeriesTakesItsOwnershipFromTheFirstOverride(t *testing.T) {
	f := newCalFixture(t, false)
	s := model.EventSeries{UID: "u1", Overrides: []model.EventOverride{{RecurrenceID: model.UTCTime(utc(2026, 12, 10, 9)),
		Details: ev{title: "Mine", organizer: "anna@example.org"}.details()}}}
	f.remote("/cal/work/a.ics", s, "")
	if !f.theEvent().IsEditable {
		t.Fatal("not editable")
	}
}

func TestApplyAgainIsRefusedWhenTheServersVersionIsNotOurs(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	f.conflicted(id, single("u1", ev{title: "Theirs", organizer: "boss@example.org"}.details()))
	expectError(t, f.s.ApplyEventConflictAgain(ctx, id), ErrReadOnly)
	if len(f.pendingEvents()) != 0 || f.theEvent().Conflict == nil {
		t.Fatal("the conflict is not held")
	}
}

func TestAHeldConflictSurvivesTheServerMovingTheEventOut(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	old := model.EventDetails{Title: "Old", Start: model.UTCTime(utc(2020, 1, 1, 9)), End: model.UTCTime(utc(2020, 1, 1, 10))}
	if f.remote("/cal/work/a.ics", single("u1", old), "e10") {
		t.Fatal("the server's copy was taken over a held conflict")
	}
	if f.theEvent().Conflict == nil {
		t.Fatal("the conflict went")
	}
}

func TestAnUnreadableWindowFallsBackToTheDefault(t *testing.T) {
	f := newCalFixture(t, false)
	_, err := f.s.db.ExecContext(ctx, `INSERT OR REPLACE INTO calendar_meta (key, value) VALUES ('windowFrom', 'nan'), ('windowTo', 'inf')`)
	f.must(err)
	soon := time.Now().Add(10 * 24 * time.Hour).Truncate(time.Second)
	_, err = f.s.CreateEvent(ctx, model.EventDetails{Title: "Soon", Start: model.UTCTime(soon), End: model.UTCTime(soon.Add(time.Hour))}, nil, f.cal.ID)
	f.must(err)
	found, err := f.s.Occurrences(ctx, soon.Add(-24*time.Hour), soon.Add(24*time.Hour), nil)
	f.must(err)
	if len(found) != 1 {
		t.Fatalf("%d found", len(found))
	}
}

func TestTheDefaultCalendarSkipsAFlaggedOneThatBecameReadOnly(t *testing.T) {
	f := newFixture(t)
	f.account.CalDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/a/", Name: "A"}, {Href: "/b/", Name: "B"}}))
	cals, err := f.s.Calendars(ctx, f.account.ID)
	f.must(err)
	f.must(f.s.SetDefaultCalendar(ctx, cals[1].ID))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/a/", Name: "A"}, {Href: "/b/", Name: "B", IsReadOnly: true}}))
	def, ok, err := f.s.DefaultCalendar(ctx)
	f.must(err)
	if !ok || def.Href != "/a/" {
		t.Fatalf("default %+v", def)
	}
}

func TestAnEditDuringASendStaysQueued(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
	sent := f.firstPending()
	f.must(f.s.UpdateEvent(ctx, id, meeting("Second"), nil, wholeEvent))
	f.done(id, sent.Revision, "/cal/work/a.ics", "e2", single("u1", meeting("First")))
	left := f.firstPending()
	if left.ETag != "e2" || left.Revision <= sent.Revision || len(left.Edits) != 1 {
		t.Fatalf("left %+v", left)
	}
	if f.theEvent().Occurrence.Details.Title != "Second" {
		t.Fatal("the newer edit is not shown")
	}
	f.done(id, left.Revision, "/cal/work/a.ics", "e3", single("u1", meeting("Second")))
	if len(f.pendingEvents()) != 0 {
		t.Fatal("still queued")
	}
}

func TestAConflictDuringANewerEditHoldsTheEdits(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
	f.must(f.s.UpdateEvent(ctx, id, meeting("Second"), nil, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	shown := f.theEvent()
	if shown.Occurrence.Details.Title != "Theirs" || shown.Conflict == nil || shown.Conflict.Details.Title != "Second" {
		t.Fatalf("shown %+v", shown)
	}
	if len(f.pendingEvents()) != 0 || f.etags()["/cal/work/a.ics"] != "e9" {
		t.Fatal("the server's version is not held")
	}
	f.must(f.s.ApplyEventConflictAgain(ctx, id))
	q := f.firstPending()
	if q.ETag != "e9" || len(q.Edits) != 2 || f.theEvent().Occurrence.Details.Title != "Second" {
		t.Fatalf("queued %+v", q)
	}
}

func TestAConflictDuringANewerDeleteIsAFailedChange(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	shown := f.theEvent()
	if shown.Occurrence.Details.Title != "Theirs" || shown.Conflict != nil || !shown.ChangeFailed || len(f.pendingEvents()) != 0 {
		t.Fatalf("shown %+v", shown)
	}
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	again := f.firstPending()
	if len(again.Edits) != 1 || !isEventDelete(again.Edits[0]) || again.ETag != "e9" {
		t.Fatalf("again %+v", again)
	}
}

func TestADeleteThatMeetsAConflictIsAFailedChangeUntilDiscarded(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	shown := f.theEvent()
	if shown.Occurrence.Details.Title != "Theirs" || !shown.ChangeFailed || shown.Conflict != nil || len(f.pendingEvents()) != 0 {
		t.Fatalf("shown %+v", shown)
	}
	theirs := single("u1", meeting("Theirs"))
	f.must(f.s.RestoreEventServerVersion(ctx, id, &theirs))
	if d := f.theEvent(); d.ChangeFailed || d.Occurrence.Details.Title != "Theirs" || len(f.pendingEvents()) != 0 {
		t.Fatalf("discarded %+v", d)
	}
}

func TestAStaleFailureLeavesTheNewerEditQueued(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
	sent := f.firstPending()
	f.must(f.s.UpdateEvent(ctx, id, meeting("Second"), nil, wholeEvent))
	f.must(f.s.EventChangeFailed(ctx, id, sent.Revision))
	p := f.pendingEvents()
	if len(p) != 1 || p[0].Revision == sent.Revision || f.theEvent().ChangeFailed || f.theEvent().Occurrence.Details.Title != "Second" {
		t.Fatalf("queued %+v", p)
	}
}

func TestAConflictAfterADiscardDuringTheSendShowsTheServersEvent(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("First"), nil, wholeEvent))
	server := single("u1", meeting(""))
	f.must(f.s.RestoreEventServerVersion(ctx, id, &server))
	f.conflicted(id, single("u1", meeting("Theirs")))
	shown := f.theEvent()
	if shown.Occurrence.Details.Title != "Theirs" || shown.Conflict != nil || len(f.pendingEvents()) != 0 || f.etags()["/cal/work/a.ics"] != "e9" {
		t.Fatalf("shown %+v", shown)
	}
}

func TestACreateDuringItsSendBecomesAnUpdate(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting("A"), nil, f.cal.ID)
	f.must(err)
	sent := f.firstPending()
	f.must(f.s.SetEventCreateTarget(ctx, id, "/cal/work/new.ics", []byte("n")))
	if href, _, ok, _ := f.s.EventCreateTarget(ctx, id); !ok || href != "/cal/work/new.ics" {
		t.Fatal("no target")
	}
	f.must(f.s.UpdateEvent(ctx, id, meeting("B"), nil, wholeEvent))
	f.done(id, sent.Revision, "/cal/work/new.ics", "e1", single("u", meeting("A")))
	left := f.firstPending()
	if len(left.Edits) != 1 || left.Edits[0].Kind != model.EditUpdate || left.Href != "/cal/work/new.ics" {
		t.Fatalf("left %+v", left)
	}
	if _, _, ok, _ := f.s.EventCreateTarget(ctx, id); ok {
		t.Fatal("the target stayed")
	}
}

func TestAnInvitedEventCannotBeEdited(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", ev{organizer: "boss@example.org", attendees: []model.Attendee{{Email: "anna@example.org"}}}.details()), "")
	shown := f.theEvent()
	if shown.IsEditable {
		t.Fatal("an invitation is editable")
	}
	expectError(t, f.s.UpdateEvent(ctx, shown.ID, meeting("Mine"), nil, wholeEvent), ErrReadOnly)
	expectError(t, f.s.DeleteEvent(ctx, shown.ID, wholeEvent), ErrReadOnly)
	f.remote("/cal/work/b.ics", single("u2", ev{title: "Own", organizer: "Anna@Example.org"}.details()), "")
	if !f.titled("Own").IsEditable {
		t.Fatal("the owner's own event is not editable")
	}
}

func TestAReadOnlyCalendarRefusesEdits(t *testing.T) {
	f := newCalFixture(t, true)
	_, err := f.s.CreateEvent(ctx, meeting(""), nil, f.cal.ID)
	expectError(t, err, ErrReadOnly)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	shown := f.theEvent()
	if shown.IsEditable {
		t.Fatal("editable")
	}
	expectError(t, f.s.DeleteEvent(ctx, shown.ID, wholeEvent), ErrReadOnly)
}

func TestTheOwnersTentativeReplyDrawsTentative(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", ev{organizer: "boss@example.org",
		attendees: []model.Attendee{{Email: "ANNA@example.org", Response: model.ResponseTentative}}}.details()), "")
	shown := f.theEvent()
	if shown.Occurrence.Details.Status != model.StatusConfirmed || !shown.IsTentative {
		t.Fatalf("shown %+v", shown)
	}
	f.remote("/cal/work/b.ics", single("u2", ev{title: "Plain", day: 11}.details()), "")
	if f.titled("Plain").IsTentative {
		t.Fatal("a plain event is tentative")
	}
}

func TestAnEventIsFoundByUIDAndRecurrenceID(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", recurring("u1", meeting("")), "")
	second := model.UTCTime(utc(2026, 12, 17, 9))
	found, ok, err := f.s.EventByUID(ctx, f.account.ID, "u1", &second)
	f.must(err)
	if !ok || *found.Occurrence.RecurrenceID != second || !found.Occurrence.Start.Equal(utc(2026, 12, 17, 9)) {
		t.Fatalf("found %+v", found)
	}
	if _, ok, _ := f.s.EventByUID(ctx, f.account.ID, "nope", nil); ok {
		t.Fatal("found an unknown uid")
	}
	byID, ok, err := f.s.Event(ctx, found.ID, &second)
	f.must(err)
	if !ok || !byID.Occurrence.Start.Equal(utc(2026, 12, 17, 9)) {
		t.Fatalf("by id %+v", byID)
	}
}

func TestAQueuedEventIsNotOverwrittenByTheServer(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	if f.remote("/cal/work/a.ics", single("u1", meeting("Theirs")), "e2") {
		t.Fatal("taken over a queued change")
	}
	if f.theEvent().Occurrence.Details.Title != "Mine" || f.etags()["/cal/work/a.ics"] != "e1" {
		t.Fatal("overwritten")
	}
}

func TestAConflictKeepsBothVersions(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	shown := f.theEvent()
	if shown.Occurrence.Details.Title != "Theirs" || shown.Conflict == nil || shown.Conflict.Kind != model.EditUpdate ||
		shown.Conflict.Details.Title != "Mine" || shown.ConflictChanges != 1 || len(f.pendingEvents()) != 0 {
		t.Fatalf("shown %+v", shown)
	}
}

func TestApplyAgainQueuesAnUpdate(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	sent := f.firstPending()
	f.conflicted(id, single("u1", meeting("Theirs")))
	f.must(f.s.ApplyEventConflictAgain(ctx, id))
	if shown := f.theEvent(); shown.Conflict != nil || shown.Occurrence.Details.Title != "Mine" {
		t.Fatalf("shown %+v", shown)
	}
	if q := f.firstPending(); q.ETag != "e9" || q.Revision <= sent.Revision {
		t.Fatalf("queued %+v", q)
	}
}

func TestDiscardDropsTheOwnersVersion(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	f.conflicted(id, single("u1", meeting("Theirs")))
	f.must(f.s.DiscardEventConflict(ctx, id))
	if shown := f.theEvent(); shown.Conflict != nil || shown.Occurrence.Details.Title != "Theirs" || len(f.pendingEvents()) != 0 {
		t.Fatalf("shown %+v", shown)
	}
}

func TestAFailedChangeMarksTheEvent(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	sent := f.firstPending()
	for want := 1; want <= 2; want++ {
		if n, err := f.s.EventChangeAttempted(ctx, id, sent.Revision, time.Unix(int64(want)*600, 0), 10*time.Minute); err != nil || n != want {
			t.Fatalf("attempts %d %v", n, err)
		}
	}
	f.must(f.s.EventChangeFailed(ctx, id, sent.Revision))
	if len(f.pendingEvents()) != 0 || !f.theEvent().ChangeFailed {
		t.Fatal("not marked failed")
	}
}

func TestARemovedCalendarKeepsTheEventsWithQueuedChanges(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("Queued")), "")
	f.remote("/cal/work/b.ics", single("u2", ev{title: "Plain", day: 11}.details()), "")
	f.must(f.s.UpdateEvent(ctx, f.titled("Queued").ID, meeting("Queued 2"), nil, wholeEvent))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, nil))
	if cals, _ := f.s.Calendars(ctx, f.account.ID); len(cals) != 0 {
		t.Fatal("the calendar is still listed")
	}
	left := f.all()
	if !slices.Equal(titles(left), []string{"Queued 2"}) || !left[0].ChangeFailed {
		t.Fatalf("left %v", titles(left))
	}
	if n, _ := f.s.PendingEventChangeCount(ctx, f.account.ID); n != 0 {
		t.Fatal("still queued")
	}
}

func TestClearingCalendarsRemovesEverything(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	f.must(f.s.ClearCalendars(ctx, f.account.ID))
	if cals, _ := f.s.AllCalendars(ctx); len(cals) != 0 || len(f.all()) != 0 {
		t.Fatal("something is left")
	}
}

func TestTheDefaultCalendarFallsBackToTheFirstWritable(t *testing.T) {
	f := newFixture(t)
	f.account.CalDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	if _, ok, _ := f.s.DefaultCalendar(ctx); ok {
		t.Fatal("a default without calendars")
	}
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{
		{Href: "/ro/", Name: "Holidays", Color: ptr(0x112233), IsReadOnly: true}, {Href: "/rw/", Name: "Home"}, {Href: "/rw2/", Name: "Work"},
	}))
	cals, err := f.s.Calendars(ctx, f.account.ID)
	f.must(err)
	var work model.CalendarID
	for _, c := range cals {
		if c.Href == "/ro/" && c.Color != 0x112233 {
			t.Fatalf("colour %x", c.Color)
		}
		if c.Href == "/rw2/" {
			work = c.ID
		}
	}
	if def, ok, _ := f.s.DefaultCalendar(ctx); !ok || def.Href != "/rw/" {
		t.Fatalf("default %+v", def)
	}
	f.must(f.s.SetDefaultCalendar(ctx, work))
	if def, _, _ := f.s.DefaultCalendar(ctx); def.Href != "/rw2/" {
		t.Fatalf("default %+v", def)
	}
	all, _ := f.s.AllCalendars(ctx)
	n := 0
	for _, c := range all {
		if c.IsDefault {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d defaults", n)
	}
	expectError(t, f.s.SetDefaultCalendar(ctx, 999), ErrNoSuchCalendar)
}

func TestSyncStateIsKeptPerCalendar(t *testing.T) {
	f := newCalFixture(t, false)
	if tok, _ := f.s.CalendarSyncToken(ctx, f.cal.ID); tok != "" {
		t.Fatal("a token before any")
	}
	if day, _ := f.s.WindowListedFrom(ctx, f.cal.ID); day != 0 {
		t.Fatal("a day before any")
	}
	f.must(f.s.SetCalendarSyncToken(ctx, f.cal.ID, "tok"))
	f.must(f.s.SetWindowListedFrom(ctx, f.cal.ID, 20_261_101))
	if tok, _ := f.s.CalendarSyncToken(ctx, f.cal.ID); tok != "tok" {
		t.Fatal("token lost")
	}
	if day, _ := f.s.WindowListedFrom(ctx, f.cal.ID); day != 20_261_101 {
		t.Fatal("day lost")
	}
}

func TestRemovingRemoteObjectsSparesQueuedEvents(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("A")), "")
	f.remote("/cal/work/b.ics", single("u2", ev{title: "B", day: 11}.details()), "")
	f.must(f.s.UpdateEvent(ctx, f.titled("A").ID, meeting("A2"), nil, wholeEvent))
	f.must(f.s.RemoveRemoteEvents(ctx, f.cal.ID, []string{"/cal/work/a.ics", "/cal/work/b.ics"}))
	if got := titles(f.all()); !slices.Equal(got, []string{"A2"}) {
		t.Fatalf("left %v", got)
	}
}

func TestLayingOutAgainFollowsThePhonesZone(t *testing.T) {
	f := newCalFixture(t, false)
	floating := model.EventDetails{Title: "Standup", Start: model.Floating(model.CivilTime{Year: 2026, Month: 12, Day: 10, Hour: 9}),
		End: model.Floating(model.CivilTime{Year: 2026, Month: 12, Day: 10, Hour: 10})}
	f.remote("/cal/work/a.ics", single("u1", floating), "")
	if !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 10, 9)) {
		t.Fatal("not laid out in UTC")
	}
	f.must(f.s.ReexpandAll(ctx, Window{From: calWindow.From, To: calWindow.To, Zone: stockholm}, 20_261_107))
	if !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 10, 8)) {
		t.Fatalf("start %v", f.theEvent().Occurrence.Start)
	}
}

func TestStoredNonsenseIsReadAsNothing(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	_, err := f.s.db.ExecContext(ctx, `UPDATE event SET series_json = 'not json', pending_json = '[{', conflict_json = 'x'`)
	f.must(err)
	_, err = f.s.db.ExecContext(ctx, `UPDATE occurrence SET details_json = '{"start":{"kind":"nope"}}'`)
	f.must(err)
	if len(f.all()) != 0 {
		t.Fatal("an unreadable occurrence is shown")
	}
	if _, ok := f.series(id); ok {
		t.Fatal("an unreadable series is read")
	}
	expectError(t, f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent), ErrUnreadableEvent)
	if len(f.pendingEvents()) != 0 {
		t.Fatal("an unreadable queue is read")
	}
}

func TestDiscardingAFailedChangeRestoresTheServersVersion(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("Theirs")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, ev{title: "Mine", hour: 11}.details(), nil, wholeEvent))
	f.must(f.s.EventChangeFailed(ctx, id, f.firstPending().Revision))
	if !f.theEvent().ChangeFailed {
		t.Fatal("not failed")
	}
	theirs := single("u1", meeting("Theirs"))
	f.must(f.s.RestoreEventServerVersion(ctx, id, &theirs))
	r := f.theEvent()
	if r.Occurrence.Details.Title != "Theirs" || !r.Occurrence.Start.Equal(utc(2026, 12, 10, 9)) || r.ChangeFailed || len(f.pendingEvents()) != 0 {
		t.Fatalf("restored %+v", r)
	}
	if !f.remote("/cal/work/a.ics", single("u1", meeting("Newer")), "e2") || f.theEvent().Occurrence.Details.Title != "Newer" {
		t.Fatal("the next sync does not take the server's object")
	}
}

func TestDiscardingACreateTheServerNeverHadRemovesIt(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting("Never sent"), nil, f.cal.ID)
	f.must(err)
	f.must(f.s.EventChangeFailed(ctx, id, f.firstPending().Revision))
	if held, err := f.s.ServerEvent(ctx, id); err != nil || held != nil {
		t.Fatalf("server copy %q %v", held, err)
	}
	f.must(f.s.RestoreEventServerVersion(ctx, id, nil))
	if len(f.all()) != 0 {
		t.Fatal("still held")
	}
}

func TestAnUnreadableServerObjectIsFetchedAgain(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("Theirs")), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent))
	f.must(f.s.EventChangeFailed(ctx, id, f.firstPending().Revision))
	f.must(f.s.SetCalendarSyncToken(ctx, f.cal.ID, "t1"))
	if held, _ := f.s.ServerEvent(ctx, id); string(held) != "BEGIN:VCALENDAR" {
		t.Fatalf("server copy %q", held)
	}
	f.must(f.s.RestoreEventServerVersion(ctx, id, nil))
	if f.theEvent().ChangeFailed {
		t.Fatal("still failed")
	}
	if f.etags()["/cal/work/a.ics"] == "e1" {
		t.Fatal("its tag stayed, so it is not fetched again")
	}
	if tok, _ := f.s.CalendarSyncToken(ctx, f.cal.ID); tok != "" {
		t.Fatal("the sync token stayed")
	}
}

// TestAGraphAccountTakesEventEdits: an account whose calendars come over Graph has calendars and
// takes edits without a CalDAV address.
func TestAGraphAccountTakesEventEdits(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("me/events/e1", single("e1", meeting("Held")), "")
	f.account.CalDAV, f.account.CalendarVia = "", model.CalendarViaGraph
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/cal/work/", Name: "Work"}}))
	if cals, _ := f.s.Calendars(ctx, f.account.ID); len(cals) != 1 {
		t.Fatal("no calendar")
	}
	f.must(f.s.UpdateEvent(ctx, f.theEvent().ID, meeting("Edited"), nil, wholeEvent))
	_, err := f.s.CreateEvent(ctx, ev{title: "New", day: 11}.details(), nil, f.cal.ID)
	f.must(err)
	if len(f.pendingEvents()) != 2 {
		t.Fatal("not queued")
	}
}

func TestAnAccountWithoutCalendarsTakesNoneAndNoEdits(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("")), "")
	id := f.theEvent().ID
	f.account.CalDAV = ""
	f.must(f.s.SaveAccount(ctx, f.account))
	_, err := f.s.CreateEvent(ctx, meeting(""), nil, f.cal.ID)
	expectError(t, err, ErrNoCalDAV)
	expectError(t, f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent), ErrNoCalDAV)
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/new/", Name: "New"}}))
	if cals, _ := f.s.Calendars(ctx, f.account.ID); len(cals) != 0 {
		t.Fatal("calendars kept without CalDAV")
	}
}

func TestSkippedObjectsAreRememberedByTheirETag(t *testing.T) {
	f := newCalFixture(t, false)
	f.must(f.s.SetSkippedEvent(ctx, f.cal.ID, "/cal/work/bad.ics", "b1", true))
	f.must(f.s.SetSkippedEvent(ctx, f.cal.ID, "/cal/work/old.ics", "o1", false))
	skipped, err := f.s.SkippedEvents(ctx, f.cal.ID)
	f.must(err)
	want := map[string]SkippedEvent{"/cal/work/bad.ics": {ETag: "b1", Refused: true}, "/cal/work/old.ics": {ETag: "o1"}}
	if !reflect.DeepEqual(skipped, want) {
		t.Fatalf("skipped %v", skipped)
	}
	if n, _ := f.s.RefusedEventCount(ctx, f.cal.ID); n != 1 {
		t.Fatalf("refused %d", n)
	}
	f.must(f.s.RemoveSkippedEvents(ctx, f.cal.ID, []string{"/cal/work/bad.ics"}))
	if skipped, _ := f.s.SkippedEvents(ctx, f.cal.ID); len(skipped) != 1 {
		t.Fatalf("skipped %v", skipped)
	}
}

func TestDroppingAnUnsentDeleteRemovesTheEventUnlessEditedSince(t *testing.T) {
	f := newCalFixture(t, false)
	id, err := f.s.CreateEvent(ctx, meeting(""), nil, f.cal.ID)
	f.must(err)
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	rev := f.firstPending().Revision
	f.must(f.s.DropEventChange(ctx, id, rev-1))
	if len(f.pendingEvents()) != 1 {
		t.Fatal("dropped at an older revision")
	}
	f.must(f.s.DropEventChange(ctx, id, rev))
	if len(f.pendingEvents()) != 0 {
		t.Fatal("not dropped")
	}
	f.must(f.s.DropEventChange(ctx, id, rev))
}

func TestARemovedCalendarLeavesNothingInTheSearch(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", single("u1", meeting("Styrelsemöte")), "")
	f.must(f.s.ClearCalendars(ctx, f.account.ID))
	var n int
	f.must(f.s.db.QueryRowContext(ctx, `SELECT count(*) FROM occurrence_fts`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d search entries left", n)
	}
}

func TestANewRuleDropsTheOverridesButTheSameRuleKeepsThem(t *testing.T) {
	f := newCalFixture(t, false)
	f.remote("/cal/work/a.ics", overridden("", ev{title: "Moved", day: 17, hour: 11}.details()), "")
	id := f.theEvent().ID
	// The same rule as held, but for its interval left to its default.
	f.must(f.s.UpdateEvent(ctx, id, meeting("Renamed"), &model.RecurrenceRule{Freq: model.Weekly, Count: ptr(4)}, wholeEvent))
	if s, _ := f.series(id); len(s.Overrides) != 1 {
		t.Fatal("the same rule dropped the override")
	}
	f.must(f.s.UpdateEvent(ctx, id, meeting("Renamed"), &model.RecurrenceRule{Freq: model.Weekly, Interval: 1, Count: ptr(3)}, wholeEvent))
	if s, _ := f.series(id); len(s.Overrides) != 0 {
		t.Fatal("a new rule kept the override")
	}
}
