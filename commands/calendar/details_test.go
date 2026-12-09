// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// calendarNamed is the calendar.list row of that name.
func (f *fixture) calendarNamed(name string) calendarcmd.Calendar {
	f.t.Helper()
	a, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, "")
	for _, c := range a.Calendars {
		if c.Name == name {
			return c
		}
	}
	f.t.Fatalf("no calendar %q in %+v", name, a.Calendars)
	return calendarcmd.Calendar{}
}

// overGraph makes the account's calendars come over Graph from now on, its calendars kept.
func (f *fixture) overGraph() {
	f.t.Helper()
	f.account.CalendarVia = model.CalendarViaGraph
	if err := f.env.Accounts.Store.SaveAccount(ctx, f.account); err != nil {
		f.t.Fatal(err)
	}
}

// A list's rows carry their notes, where the app finds a meeting's link.
func TestAListRowCarriesItsNotes(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("p", "Planning", 2, "DESCRIPTION:Join at https://meet.example.org/x"), "p", f.work)
	f.connect()
	if got := f.only("Planning").Notes; got != "Join at https://meet.example.org/x" {
		t.Errorf("notes %q", got)
	}
	found, _ := answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "planning"}, "")
	if len(found.Events) != 1 || found.Events[0].Notes != "Join at https://meet.example.org/x" {
		t.Errorf("search %+v", found.Events)
	}
}

// A calendar counts the objects its server gave that could not be read.
func TestACalendarCountsItsRefusedEvents(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("p", "Planning", 2), "p", f.work)
	// In the window the server lists, and no calendar object: it never ends.
	f.caldav.PutEvent("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:bad\r\nRRULE:FREQ=DAILY\r\n", "bad", f.work)
	f.connect()
	if got := f.calendarNamed("Work").Refused; got != 1 {
		t.Errorf("refused %d", got)
	}
}

// Calendars narrow a list to those named, its later pages too.
func TestTheEventsOfSomeCalendarsAreListed(t *testing.T) {
	f := newFixture(t)
	home := f.caldav.AddCalendar("Home", davserver.Calendar{})
	other := f.caldav.AddCalendar("Other", davserver.Calendar{})
	f.caldav.PutEvent(event("a", "Planning", 2), "a", f.work)
	f.caldav.PutEvent(event("h", "Dentist", 3), "h", home)
	f.caldav.PutEvent(event("h2", "Gym", 4), "h2", home)
	f.caldav.PutEvent(event("o", "Elsewhere", 5), "o", other)
	f.connect()
	named := f.calendarNamed("Work").ID + "," + f.calendarNamed("Home").ID
	first, res := answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"calendars": named, "limit": "2"}, "")
	rest, _ := answer[calendarcmd.EventsAnswer](f, "calendar.events", nil, res.Next)
	if got := titles(append(first.Events, rest.Events...)); !slices.Equal(got, []string{"Planning", "Dentist", "Gym"}) {
		t.Errorf("listed %q", got)
	}
	if _, err := f.run("calendar.events", map[string]string{"calendars": "k1,e2"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("an event's id among the calendars: %v", err)
	}
}

// A search finds an event once, by a word's start; an invitation the owner declined is left out.
func TestASearchFindsEachEventOnceAndNoDeclinedInvitation(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("c", "Standup", 5, "RRULE:FREQ=DAILY;COUNT=3"), "c", f.work)
	f.caldav.PutEvent(invitation("inv", "Standup with Org"), "inv", f.work)
	f.connect()
	found, _ := answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "stand"}, "")
	if got := titles(found.Events); !slices.Equal(got, []string{"Standup", "Standup with Org"}) {
		t.Fatalf("found %q", got)
	}
	if _, err := f.run("calendar.respond", map[string]string{"id": f.only("Standup with Org").ID, "answer": "decline"}); err != nil {
		t.Fatal(err)
	}
	found, _ = answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "stand"}, "")
	if got := titles(found.Events); !slices.Equal(got, []string{"Standup"}) {
		t.Errorf("after declining %q", got)
	}
}

// An event read alone says how it repeats, the zone it is written in and what the owner can do.
func TestAnEventReadAloneSaysWhatTheDetailsShow(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:s",
		"DTSTAMP:20261101T080000Z", "DTSTART;TZID=Europe/Stockholm:20261120T090000", "DTEND;TZID=Europe/Stockholm:20261120T100000",
		"SUMMARY:Standup", "RRULE:FREQ=DAILY;COUNT=3", "END:VEVENT", "END:VCALENDAR"}, "\r\n")+"\r\n", "s", f.work)
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.connect()
	standup := f.events(nil)[slices.IndexFunc(f.events(nil), func(e calendarcmd.Event) bool { return e.Title == "Standup" })]
	got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": standup.ID, "occurrence": standup.Occurrence}, "")
	e := got.Event
	if e.Rule != "FREQ=DAILY;COUNT=3" || e.Zone != "Europe/Stockholm" || e.ZoneOffset == nil || *e.ZoneOffset != 3600 {
		t.Errorf("standup %+v", e)
	}
	if e.CanAnswer || e.CanRemove || e.CanWithholdReply || e.Conflict != 0 || e.ChangeFailed {
		t.Errorf("the owner's own event %+v", e)
	}
	planning, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": f.only("Planning").ID}, "")
	if p := planning.Event; !p.CanAnswer || p.CanWithholdReply || p.Rule != "" || p.Zone != "" || p.ZoneOffset != nil {
		t.Errorf("an invitation on a server that schedules %+v", p)
	}
	f.overGraph()
	planning, _ = answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": f.only("Planning").ID}, "")
	if !planning.Event.CanWithholdReply {
		t.Errorf("over Graph an answer can go without a reply: %+v", planning.Event)
	}
}

// An event in conflict says how many of the owner's changes it holds.
func TestAnEventReadAloneCountsItsHeldChanges(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Standup").ID
	f.conflicted("a", id, "calendar.update", "Mine")
	got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": id}, "")
	if got.Event.Conflict != 1 {
		t.Errorf("conflict %d", got.Event.Conflict)
	}
}

// A change the server refused is said, and discarding it brings the server's version back; an
// event without one is left as it is.
func TestAChangeTheServerRefusedIsDiscarded(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Standup").ID
	if _, err := f.run("calendar.discard_failed", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("calendar.update", map[string]string{"id": id, "title": "Mine"}); err != nil {
		t.Fatal(err)
	}
	if got := f.pending(); got != 1 {
		t.Fatalf("pending %d", got)
	}
	if _, err := f.run("calendar.discard_failed", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if got := f.pending(); got != 1 {
		t.Fatalf("a change that did not fail was discarded: pending %d", got)
	}
	f.caldav.MakeReadOnly(f.work)
	f.env.SendChanges(t)
	got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": id}, "")
	if !got.Event.ChangeFailed {
		t.Fatalf("the refused change %+v", got.Event)
	}
	if _, err := f.run("calendar.discard_failed", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if got := f.pending(); got != 0 {
		t.Errorf("pending %d", got)
	}
	if got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": id}, ""); got.Event.Title != "Standup" || got.Event.ChangeFailed {
		t.Errorf("after discarding %+v", got.Event)
	}
}

// pending is calendar.pending's count for the account.
func (f *fixture) pending() int {
	f.t.Helper()
	a, _ := answer[calendarcmd.CountAnswer](f, "calendar.pending", map[string]string{"account": string(f.account.ID)}, "")
	return a.Count
}

// The account's changes not yet on the server are counted.
func TestTheChangesNotOnTheServerAreCounted(t *testing.T) {
	f := newFixture(t)
	f.connect()
	if got := f.pending(); got != 0 {
		t.Fatalf("pending %d", got)
	}
	if _, err := f.run("calendar.create", map[string]string{"title": "Lunch", "start": now.Add(3 * time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if got := f.pending(); got != 1 {
		t.Errorf("after a create %d", got)
	}
	f.env.SendChanges(t)
	if got := f.pending(); got != 0 {
		t.Errorf("after sending %d", got)
	}
	if _, err := f.run("calendar.pending", map[string]string{"account": "nobody"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such account: %v", err)
	}
}

// The owner's own reminder is set on an invitation, and taken off; an event that is no
// invitation is changed with calendar.update.
func TestAnInvitationKeepsTheOwnersReminder(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Planning").ID
	if _, err := f.run("calendar.reminder", map[string]string{"id": id, "minutes": "30"}); err != nil {
		t.Fatal(err)
	}
	if got := f.only("Planning").Reminder; got == nil || *got != 30 {
		t.Errorf("reminder %v", got)
	}
	if _, err := f.run("calendar.reminder", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	if got := f.only("Planning").Reminder; got != nil {
		t.Errorf("reminder taken off %v", *got)
	}
	if _, err := f.run("calendar.reminder", map[string]string{"id": f.only("Standup").ID, "minutes": "5"}); code(err) != calendarcmd.CodeNotEditable {
		t.Errorf("the owner's own event: %v", err)
	}
	if _, err := f.run("calendar.reminder", map[string]string{"id": id, "minutes": "-5"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a reminder after the start: %v", err)
	}
}

// Declining with remove takes the invitation out of the calendar and replies; it goes only with
// a decline, and never under the drafts rule.
func TestADeclineWithRemoveTakesTheInvitationOut(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.connect()
	id := f.only("Planning").ID
	if _, err := f.run("calendar.respond", map[string]string{"id": id, "answer": "accept", "remove": "yes"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("remove with accept: %v", err)
	}
	if _, err := f.runAs(true, "calendar.respond", map[string]string{"id": id, "answer": "decline", "remove": "yes"}, ""); code(err) != protocol.CodeRefused {
		t.Errorf("remove under drafts: %v", err)
	}
	got, _ := answer[calendarcmd.RespondAnswer](f, "calendar.respond", map[string]string{"id": id, "answer": "decline", "remove": "yes", "send": "no"}, "")
	if got.Response != "declined" || !got.Sent {
		t.Errorf("answered %+v", got)
	}
	if slices.Contains(titles(f.events(nil)), "Planning") {
		t.Error("still listed")
	}
	f.env.SendChanges(t)
	if got := f.mailed()[organizer]; !slices.Equal(got, []string{"REPLY"}) {
		t.Errorf("the organiser was mailed %q", got)
	}
}

// A calendar of an account is made the default one; a read-only one is not.
func TestTheDefaultCalendarIsChosen(t *testing.T) {
	f := newFixture(t)
	f.caldav.AddCalendar("Home", davserver.Calendar{})
	f.caldav.AddCalendar("Holidays", davserver.Calendar{ReadOnly: true})
	f.connect()
	home := f.calendarNamed("Home")
	if _, err := f.run("calendar.default", map[string]string{"calendar": home.ID}); err != nil {
		t.Fatal(err)
	}
	if !f.calendarNamed("Home").Default || f.calendarNamed("Work").Default {
		t.Error("the default calendar did not change")
	}
	if _, err := f.run("calendar.default", map[string]string{"calendar": f.calendarNamed("Holidays").ID}); code(err) != calendarcmd.CodeNotEditable {
		t.Errorf("a read-only calendar: %v", err)
	}
}

// A rule is checked against what the calendar can hold: any rule on CalDAV, only Graph's
// patterns over Graph.
func TestARuleIsCheckedAgainstTheCalendar(t *testing.T) {
	f := newFixture(t)
	f.connect()
	work := f.calendarNamed("Work").ID
	check := func(rule string) bool {
		a, _ := answer[calendarcmd.HoldsAnswer](f, "calendar.rule_check", map[string]string{"calendar": work, "rule": rule,
			"start": "2026-11-20T09:00:00[Europe/Stockholm]"}, "")
		return a.Holds
	}
	if !check("FREQ=HOURLY;INTERVAL=4;COUNT=3") {
		t.Error("CalDAV holds any rule")
	}
	f.overGraph()
	if check("FREQ=HOURLY;INTERVAL=4;COUNT=3") || !check("FREQ=WEEKLY;BYDAY=FR") {
		t.Error("Graph holds only its patterns")
	}
	if _, err := f.run("calendar.rule_check", map[string]string{"calendar": work, "rule": "FREQ", "start": "2026-11-20"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("no rule: %v", err)
	}
	if _, err := f.run("calendar.rule_check", map[string]string{"calendar": work, "rule": "FREQ=DAILY", "start": "Friday"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("no start: %v", err)
	}
}

// A feed is previewed without keeping anything: its name and how many events it holds; a feed
// that can't be fetched says why.
func TestAFeedIsPreviewedAndNothingKept(t *testing.T) {
	f := newFixture(t)
	feed := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		if strings.Contains(r.Path, "gone") {
			return httpserver.Response{Status: 404}
		}
		return httpserver.Response{Status: 200, Body: []byte(strings.Replace(event("pub", "Published", 4), "VERSION:2.0",
			"VERSION:2.0\r\nX-WR-CALNAME:Holidays feed", 1))}
	})
	f.connect()
	res, err := f.run("subscriptions.preview", map[string]string{"address": feed.URL + "/feed.ics?token=s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(res.Payload); strings.Contains(string(b)+res.Answer, "s3cr3t") {
		t.Errorf("the address is in the answer: %s", b)
	}
	if got := payload[calendarcmd.PreviewAnswer](t, res); got.Name != "Holidays feed" || got.Events != 1 {
		t.Errorf("preview %+v", got)
	}
	if a, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, ""); len(a.Calendars) != 1 {
		t.Errorf("kept %+v", a.Calendars)
	}
	_, err = f.run("subscriptions.preview", map[string]string{"address": feed.URL + "/gone.ics?token=s3cr3t"})
	if code(err) != calendarcmd.CodeSubscriptionFailed || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("a feed that is gone: %v", err)
	}
	var said struct {
		Failure string `json:"failure"`
	}
	if json.Unmarshal(failurePayload(err), &said) != nil || said.Failure != string(model.FailureUnpublished) {
		t.Errorf("payload %s", failurePayload(err))
	}
	if _, err := f.run("subscriptions.preview", map[string]string{"address": "ftp://example.org/c.ics"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("not https: %v", err)
	}
}

// A subscription takes the colour given, is renamed and recoloured, and says its host and when it
// was fetched; a calendar that is no subscription is not one to update.
func TestASubscriptionIsColouredAndRenamed(t *testing.T) {
	f := newFixture(t)
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		return httpserver.Response{Status: 200, Body: []byte(event("pub", "Published", 4))}
	})
	f.connect()
	added, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.add", map[string]string{"address": feed.URL + "/f.ics?token=s3cr3t",
		"name": "Feed", "color": "#12AB34"}, "")
	if c := added.Calendar; c.Color != "#12AB34" || c.Host != "127.0.0.1" || c.FetchedAt == "" {
		t.Errorf("added %+v", c)
	}
	if at, err := time.Parse(time.RFC3339, added.Calendar.FetchedAt); err != nil || !at.Equal(now) {
		t.Errorf("fetched at %q", added.Calendar.FetchedAt)
	}
	updated, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.update", map[string]string{"calendar": added.Calendar.ID,
		"name": "Renamed", "color": "#000080"}, "")
	if c := updated.Calendar; c.Name != "Renamed" || c.Color != "#000080" || !c.Subscribed {
		t.Errorf("updated %+v", c)
	}
	if c := f.calendarNamed("Renamed"); c.Color != "#000080" || c.Host != "127.0.0.1" {
		t.Errorf("listed %+v", c)
	}
	if _, err := f.run("subscriptions.update", map[string]string{"calendar": f.calendarNamed("Work").ID, "name": "x", "color": "#000000"}); code(err) != protocol.CodeNotFound {
		t.Errorf("an account's calendar: %v", err)
	}
	for _, color := range []string{"red", "#12345", "#GGGGGG"} {
		if _, err := f.run("subscriptions.update", map[string]string{"calendar": added.Calendar.ID, "name": "x", "color": color}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("colour %q: %v", color, err)
		}
	}
}

// failurePayload is the payload a command's failure carries; nil for none.
func failurePayload(err error) json.RawMessage {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Payload
	}
	return nil
}

// #183: words with a range list the occurrences in that range that match, each once, a changed
// occurrence of a series among them under its own title.
func TestWordsWithARangeListEveryMatchingOccurrenceOnce(t *testing.T) {
	f := newFixture(t)
	start := now.Add(5 * time.Hour)
	second := start.Add(24 * time.Hour)
	ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
		"BEGIN:VEVENT", "UID:s", "DTSTAMP:20261101T080000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)),
		"SUMMARY:Standup", "RRULE:FREQ=DAILY;COUNT=3", "END:VEVENT",
		"BEGIN:VEVENT", "UID:s", "DTSTAMP:20261101T080000Z", "RECURRENCE-ID:" + utcText(second), "DTSTART:" + utcText(second),
		"DTEND:" + utcText(second.Add(time.Hour)), "SUMMARY:Standup moved", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
	f.caldav.PutEvent(ics, "s", f.work)
	f.caldav.PutEvent(event("o", "Planning", 6), "o", f.work)
	f.connect()
	got, _ := answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"query": "stand"}, "")
	if want := []string{"Standup", "Standup moved", "Standup"}; !slices.Equal(titles(got.Events), want) {
		t.Errorf("stand: %q, want %q", titles(got.Events), want)
	}
	got, _ = answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"query": "moved"}, "")
	if want := []string{"Standup moved"}; !slices.Equal(titles(got.Events), want) {
		t.Errorf("moved: %q, want %q", titles(got.Events), want)
	}
	// Outside the range nothing matches.
	got, _ = answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"query": "stand", "from": "2030-01-01", "to": "2030-01-02"}, "")
	if len(got.Events) != 0 {
		t.Errorf("outside the range: %q", titles(got.Events))
	}
}
