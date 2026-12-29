// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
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
