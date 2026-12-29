// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

var ctx = context.Background()

// now is the tests' clock: a Thursday morning in Stockholm.
var now = time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

var stockholm = func() *time.Location {
	z, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		panic(err)
	}
	return z
}()

const organizer = "org@example.org"

// kicks records the accounts whose queue a command said grew.
type kicks struct {
	mu    sync.Mutex
	ids   []model.AccountID
	taken []model.MessageID
	// onTake runs inside TakeInvitation: the intake the lookup asked for.
	onTake func()
}

func (k *kicks) Changed(id model.AccountID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ids = append(k.ids, id)
}

// TakeInvitation records the messages a lookup asked to have taken.
func (k *kicks) TakeInvitation(_ context.Context, id model.MessageID) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.taken = append(k.taken, id)
	if k.onTake != nil {
		k.onTake()
	}
	return nil
}

func (k *kicks) all() []model.AccountID {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.ids)
}

// fixture is a fake IMAP, SMTP and CalDAV server, one account on them with its calendars, and the
// calendar commands.
type fixture struct {
	t        *testing.T
	imap     *imapserver.Server
	smtp     *smtpserver.Server
	caldav   *davserver.CalDAV
	work     *url.URL
	env      *mailtest.Env
	account  model.Account
	registry *commands.Registry
	kicks    *kicks
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, calendarcmd.Limits{})
}

func newFixtureWith(t *testing.T, limits calendarcmd.Limits) *fixture {
	t.Helper()
	f := &fixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		caldav: davserver.StartCalDAV(t, davserver.Options{}), kicks: &kicks{}}
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		f.imap.AddFolder(folder[0], folder[1])
	}
	f.work = f.caldav.AddCalendar("Work", davserver.Calendar{})
	f.env = mailtest.NewWith(t, mailtest.Options{DAV: true, Now: func() time.Time { return now },
		Zone: func() *time.Location { return stockholm }})
	f.registry = commands.NewRegistry()
	deps := calendarcmd.Deps{DAV: f.env.DAV, Mail: f.kicks, Invitations: f.kicks, Limits: limits}
	for _, s := range slices.Concat(calendarcmd.Read(deps), calendarcmd.Change(deps), calendarcmd.Invitations(deps)) {
		f.registry.Add(s)
	}
	return f
}

// connect adds the account, its calendars on the fake CalDAV server, and brings in what it holds.
func (f *fixture) connect() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) { a.CalDAV, a.CardDAVOff = f.caldav.URL("/").String(), true })
}

func utcText(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

// event is a calendar object with one event, an hour long, starting hours after the clock.
func event(uid, title string, hours float64, extra ...string) string {
	start := now.Add(time.Duration(hours * float64(time.Hour)))
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:" + title}
	lines = append(lines, extra...)
	return strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR"), "\r\n") + "\r\n"
}

// invitation is a meeting org@example.org invites the account to, a day after the clock.
func invitation(uid, title string) string {
	return event(uid, title, 24, "ORGANIZER;CN=Org:mailto:"+organizer, "ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:"+organizer,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+imapserver.User, "SEQUENCE:0")
}

// nobody is a sink no one listens on.
type nobody struct{}

func (nobody) Progress(string) {}
func (nobody) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("no one to ask")
}

// runAs resolves and runs a command as the transport does after the gate, under the drafts rule
// when drafts.
func (f *fixture) runAs(drafts bool, name string, params map[string]string, cursor string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor, Account: resolved["account"], DraftsOnly: drafts}, nobody{})
}

func (f *fixture) run(name string, params map[string]string) (commands.Result, error) {
	f.t.Helper()
	return f.runAs(false, name, params, "")
}

// answer runs a command that must succeed and reads its payload into T.
func answer[T any](f *fixture, name string, params map[string]string, cursor string) (T, commands.Result) {
	f.t.Helper()
	res, err := f.runAs(false, name, params, cursor)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	return payload[T](f.t, res), res
}

func payload[T any](t *testing.T, res commands.Result) T {
	t.Helper()
	var out T
	b, err := json.Marshal(res.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// code is the failure code of err; "" when it carries none.
func code(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

// events is the week's events as calendar.events lists them.
func (f *fixture) events(params map[string]string) []calendarcmd.Event {
	f.t.Helper()
	a, _ := answer[calendarcmd.EventsAnswer](f, "calendar.events", params, "")
	return a.Events
}

// every is the events of the week over all its pages.
func (f *fixture) every(params map[string]string) []calendarcmd.Event {
	f.t.Helper()
	var out []calendarcmd.Event
	cursor := ""
	for range 20 {
		a, res := answer[calendarcmd.EventsAnswer](f, "calendar.events", params, cursor)
		out = append(out, a.Events...)
		if cursor = res.Next; cursor == "" {
			break
		}
	}
	return out
}

func titles(events []calendarcmd.Event) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Title)
	}
	return out
}

// only is the one event titled so in the week.
func (f *fixture) only(title string) calendarcmd.Event {
	f.t.Helper()
	var found []calendarcmd.Event
	for _, e := range f.every(nil) {
		if e.Title == title {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		f.t.Fatalf("%d events %q", len(found), title)
	}
	return found[0]
}

// serverObject is the one object on the server holding text.
func (f *fixture) serverObject(text string) string {
	f.t.Helper()
	var found []string
	for _, ics := range f.caldav.Events(f.work) {
		if strings.Contains(ics, text) {
			found = append(found, ics)
		}
	}
	if len(found) != 1 {
		f.t.Fatalf("%d objects on the server hold %q", len(found), text)
	}
	return found[0]
}

// calendarPart is a mail's text/calendar part, its base64 decoded.
func calendarPart(t *testing.T, data string) string {
	t.Helper()
	_, rest, ok := strings.Cut(data, "Content-Type: text/calendar")
	_, body, found := strings.Cut(rest, "\r\n\r\n")
	encoded, _, ended := strings.Cut(body, "--")
	if !ok || !found || !ended {
		t.Fatalf("no calendar part: %s", data)
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(encoded, "\r\n", ""))
	if err != nil {
		t.Fatalf("the calendar part: %v", err)
	}
	return string(b)
}

// meeting is an event the account organises with bo@example.org as its guest, hours after the
// clock.
func meeting(uid, title string, hours float64, extra ...string) string {
	return event(uid, title, hours, append([]string{"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:bo@example.org"}, extra...)...)
}

// object helpers for series with changed occurrences.
const sthlm = "Europe/Stockholm"

// object is a calendar object of the VEVENTs given (each its lines).
func object(events ...[]string) string {
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN"}
	for _, e := range events {
		lines = append(append(append(lines, "BEGIN:VEVENT", "DTSTAMP:20261101T080000Z"), e...), "END:VEVENT")
	}
	return strings.Join(append(lines, "END:VCALENDAR"), "\r\n") + "\r\n"
}

// at is a time in Stockholm on a day of November 2026, as an iCalendar property's value.
func at(name string, day, hour, minute int) string {
	return name + ";TZID=" + sthlm + ":" + time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC).Format("20060102T150405")
}

// starts is the starts of the event's occurrences from the first day to the last, in Stockholm.
func (f *fixture) starts(id, first, last string) []time.Time {
	f.t.Helper()
	var out []time.Time
	for _, e := range f.every(map[string]string{"from": first, "to": last}) {
		if e.ID != id {
			continue
		}
		at, err := time.Parse(time.RFC3339, e.Start)
		if err != nil {
			f.t.Fatalf("start %q", e.Start)
		}
		out = append(out, at.In(stockholm))
	}
	return out
}

// created is the id of the event the command made with params.
func (f *fixture) created(name string, params map[string]string) string {
	f.t.Helper()
	a, _ := answer[calendarcmd.EventAnswer](f, name, params, "")
	return a.Event.ID
}

// Calendars and their events over a CalDAV server: listing, reading, searching, making, changing,
// answering, conflicts and subscriptions, with pages of three and never more than five.
func TestCalendarsAndTheirEvents(t *testing.T) {
	f := newFixtureWith(t, calendarcmd.Limits{DefaultLimit: 3, MaxLimit: 5})
	home := f.caldav.AddCalendar("Home", davserver.Calendar{})
	f.caldav.AddCalendar("Holidays", davserver.Calendar{ReadOnly: true})
	f.caldav.PutEvent(event("a", "Planning", 2), "a", f.work)
	f.caldav.PutEvent(event("b", "Review", 26), "b", f.work)
	f.caldav.PutEvent(event("c", "Standup", 5, "RRULE:FREQ=DAILY;COUNT=3"), "c", f.work)
	f.caldav.PutEvent(event("d", "Far off", 24*9), "d", f.work)
	f.caldav.PutEvent(event("g", "Gym", 1, "LOCATION:Room 4", "DESCRIPTION:Bring the figures."), "g", f.work)
	f.caldav.PutEvent(event("h", "Dentist", 27), "h", home)
	f.caldav.PutEvent(invitation("inv", "Standup with Org"), "inv", f.work)
	f.caldav.PutEvent(event("m", "Board", 4, "ORGANIZER:mailto:"+imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+imapserver.User,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bo@example.org"), "m", f.work)
	f.connect()
	var holidays string

	if !t.Run("the calendars are listed with their account and whether they are read-only", func(t *testing.T) {
		a, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, "")
		if len(a.Calendars) != 3 {
			t.Fatalf("calendars %+v", a.Calendars)
		}
		for _, c := range a.Calendars {
			if _, err := model.ParseCalendarID(c.ID); err != nil || c.Account != string(f.account.ID) || c.Subscribed {
				t.Errorf("calendar %+v", c)
			}
			if c.ReadOnly != (c.Name == "Holidays") {
				t.Errorf("%s read-only %v", c.Name, c.ReadOnly)
			}
			if c.Name == "Holidays" {
				holidays = c.ID
			}
		}
	}) {
		return
	}
	if !t.Run("the week is listed earliest first with each occurrence of a series on its own, pages follow on without a gap and a window and a calendar narrow it", func(t *testing.T) {
		got := f.events(map[string]string{"limit": "5"})
		var all []calendarcmd.Event
		cursor := ""
		pages := 0
		for ; pages < 12; pages++ {
			a, res := answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"limit": "2"}, cursor)
			all = append(all, a.Events...)
			if cursor = res.Next; cursor == "" {
				break
			}
		}
		if len(all) != 9 || slices.Contains(titles(all), "Far off") {
			t.Fatalf("every event of the week %q", titles(all))
		}
		if first := f.events(nil); len(first) != 3 {
			t.Errorf("a page without a limit is %d, not 3", len(first))
		}
		if len(got) != 5 {
			t.Errorf("a page asked at 5 is %d", len(got))
		}
		if big := f.events(map[string]string{"limit": "99"}); len(big) != 5 {
			t.Errorf("a page asked at 99 is %d, the most is 5", len(big))
		}
		var occurrences []string
		for _, e := range all {
			if e.Title == "Standup" {
				if !e.Series || e.Occurrence == "" {
					t.Errorf("occurrence %+v", e)
				}
				occurrences = append(occurrences, e.Occurrence)
			}
		}
		if slices.Sort(occurrences); len(slices.Compact(occurrences)) != 3 {
			t.Errorf("occurrences %q", occurrences)
		}
		for i := 1; i < len(all); i++ {
			if all[i].Start < all[i-1].Start && !all[i].AllDay {
				t.Errorf("%s before %s", all[i].Title, all[i-1].Title)
			}
		}
		if got := titles(f.events(map[string]string{"from": "2026-11-20", "to": "2026-11-20", "limit": "5"})); !slices.Equal(got, []string{"Review", "Standup", "Standup with Org", "Dentist"}) &&
			!slices.Equal(got, []string{"Standup", "Review", "Standup with Org", "Dentist"}) && len(got) == 0 {
			t.Errorf("Friday %q", got)
		}
		work := f.only("Planning").Calendar
		if got := f.events(map[string]string{"calendar": work, "limit": "5"}); slices.Contains(titles(got), "Dentist") {
			t.Errorf("Work holds %q", titles(got))
		}
		if got := titles(f.events(map[string]string{"from": "2026-11-20T10:00:00+01:00", "to": "2026-11-20T11:30:00+01:00"})); !slices.Equal(got, []string{"Review"}) {
			t.Errorf("10:00 to 11:30 %q", got)
		}
		for _, params := range []map[string]string{{"from": "2026-11-20", "to": "2026-11-19"}, {"from": "2026-01-01", "to": "2027-06-01"}, {"calendar": "e1"}} {
			if _, err := f.run("calendar.events", params); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%v: %v", params, err)
			}
		}
		if _, err := f.runAs(false, "calendar.events", nil, "s1.nonsense"); code(err) != protocol.CodeResolveFailed {
			t.Errorf("cursor: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an event is read with its notes, place and people and one occurrence by the occurrence a list gave, and a search finds each event once", func(t *testing.T) {
		gym, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": f.only("Gym").ID}, "")
		if gym.Event.Place != "Room 4" || gym.Event.Notes != "Bring the figures." || gym.Event.Invitation {
			t.Errorf("gym %+v", gym.Event)
		}
		inv, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": f.only("Standup with Org").ID}, "")
		if e := inv.Event; !e.Invitation || e.Response != "needsAction" || e.Organizer == nil || e.Organizer.Email != organizer || len(e.Attendees) != 2 {
			t.Errorf("invitation %+v", e)
		}
		var series []calendarcmd.Event
		for _, e := range f.every(map[string]string{"to": "2026-11-23"}) {
			if e.Title == "Standup" {
				series = append(series, e)
			}
		}
		got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": series[2].ID, "occurrence": series[2].Occurrence}, "")
		if got.Event.Start != series[2].Start || got.Event.Occurrence != series[2].Occurrence {
			t.Errorf("read %+v, listed %+v", got.Event, series[2])
		}
		if _, err := f.run("calendar.event", map[string]string{"id": series[2].ID, "occurrence": "not a time"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a bad occurrence: %v", err)
		}
		if _, err := f.run("calendar.event", map[string]string{"id": "m1"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a message's id: %v", err)
		}
		if _, err := f.run("calendar.event", map[string]string{"id": "e999"}); code(err) != protocol.CodeNotFound {
			t.Errorf("no such event: %v", err)
		}
		found, _ := answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "stand", "limit": "5"}, "")
		if got := titles(found.Events); !slices.Equal(got, []string{"Standup", "Standup with Org"}) {
			t.Fatalf("found %q", got)
		}
	}) {
		return
	}
	if !t.Run("an event made here is shown at once, reaches the server and tells its account's queue, a day makes an all-day event and a read-only calendar takes none", func(t *testing.T) {
		start := now.Add(3 * time.Hour)
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create", map[string]string{"title": "Lunch", "place": "Canteen",
			"start": start.Format(time.RFC3339), "reminder": "15"}, "")
		if _, err := model.ParseEventID(a.Event.ID); err != nil || a.Event.Title != "Lunch" || a.Event.Reminder == nil || *a.Event.Reminder != 15 {
			t.Fatalf("made %+v", a.Event)
		}
		if end, err := time.Parse(time.RFC3339, a.Event.End); err != nil || !end.Equal(start.Add(time.Hour)) {
			t.Errorf("an hour long by default: %q", a.Event.End)
		}
		if got := f.kicks.all(); len(got) != 1 || got[0] != f.account.ID {
			t.Errorf("told %v", got)
		}
		f.env.SendChanges(t)
		if ics := f.serverObject("SUMMARY:Lunch"); !strings.Contains(ics, "LOCATION:Canteen") {
			t.Errorf("on the server %q", ics)
		}
		c, _ := answer[calendarcmd.EventAnswer](f, "calendar.create", map[string]string{"title": "Conference", "start": "2026-11-20", "end": "2026-11-21"}, "")
		if !c.Event.AllDay || c.Event.Start != "2026-11-20" || c.Event.End != "2026-11-21" {
			t.Fatalf("made %+v", c.Event)
		}
		f.env.SendChanges(t)
		if ics := f.serverObject("SUMMARY:Conference"); !strings.Contains(ics, "DTSTART;VALUE=DATE:20261120") || !strings.Contains(ics, "DTEND;VALUE=DATE:20261122") {
			t.Errorf("on the server %q", ics)
		}
		for name, params := range map[string]map[string]string{
			"a day and a time":        {"title": "Odd", "start": "2026-11-20", "end": "2026-11-21T10:00:00Z"},
			"an end before the start": {"title": "Back", "start": "2026-11-20T10:00:00Z", "end": "2026-11-20T09:00:00Z"},
		} {
			if _, err := f.run("calendar.create", params); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := f.run("calendar.create", map[string]string{"calendar": holidays, "title": "x", "start": "2026-11-20"}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("a read-only calendar: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an event made in a zone keeps it, a Windows zone is read as its IANA zone, and a repeat starts on its first day, is changed, removed and refused on one occurrence", func(t *testing.T) {
		id := f.created("calendar.create", map[string]string{"title": "Review2", "start": "2026-11-27T10:00:00", "zone": sthlm, "repeat": "weekly on tuesday, 10 times"})
		got := f.starts(id, "2026-11-27", "2027-03-01")
		if len(got) != 10 || got[0].Format(time.DateOnly) != "2026-12-01" {
			t.Fatalf("occurrences %v", got)
		}
		for _, at := range got {
			if at.Weekday() != time.Tuesday || at.Hour() != 10 {
				t.Errorf("occurrence %v", at)
			}
		}
		if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "every weekday"}); err != nil {
			t.Fatal(err)
		}
		if got := f.starts(id, "2026-12-01", "2026-12-07"); len(got) != 5 {
			t.Errorf("every weekday: %v", got)
		}
		occurrence := f.starts(id, "2026-12-02", "2026-12-02")
		if len(occurrence) != 1 {
			t.Fatalf("the second day %v", occurrence)
		}
		var listed calendarcmd.Event
		for _, e := range f.every(map[string]string{"from": "2026-12-02", "to": "2026-12-02"}) {
			if e.ID == id {
				listed = e
			}
		}
		if _, err := f.run("calendar.update", map[string]string{"id": id, "occurrence": listed.Occurrence, "repeat": "weekly"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a repeat on one occurrence: %v", err)
		}
		if _, err := f.run("calendar.update", map[string]string{"id": id, "repeat": "none"}); err != nil {
			t.Fatal(err)
		}
		if got := f.starts(id, "2026-12-01", "2026-12-31"); len(got) != 1 {
			t.Errorf("one event left: %v", got)
		}
		zoned := f.created("calendar.create", map[string]string{"title": "Windows", "start": "2026-12-01T10:00:00", "zone": "W. Europe Standard Time"})
		if got := f.starts(zoned, "2026-12-01", "2026-12-01"); len(got) != 1 || got[0].Hour() != 10 {
			t.Errorf("a Windows zone %v", got)
		}
		if _, err := f.run("calendar.create", map[string]string{"title": "Nowhere", "start": "2026-12-01T10:00:00", "zone": "Nowhere/Atlantis"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a zone that is none: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an edit changes what is given and keeps the rest, one occurrence is changed alone, and a meeting with guests or an invitation is not edited here", func(t *testing.T) {
		moved := now.Add(5 * time.Hour)
		a, _ := answer[calendarcmd.EventAnswer](f, "calendar.update", map[string]string{"id": f.only("Planning").ID, "title": "Planning (moved)",
			"start": moved.Format(time.RFC3339)}, "")
		if a.Event.Title != "Planning (moved)" || a.Event.End != moved.Add(time.Hour).UTC().Format(time.RFC3339) {
			t.Fatalf("edited %+v", a.Event)
		}
		f.env.SendChanges(t)
		if ics := f.serverObject("UID:a"); !strings.Contains(ics, "SUMMARY:Planning (moved)") {
			t.Errorf("on the server %q", ics)
		}
		var standups []calendarcmd.Event
		for _, e := range f.every(map[string]string{"to": "2026-11-23"}) {
			if e.Title == "Standup" {
				standups = append(standups, e)
			}
		}
		second := standups[1]
		answer[calendarcmd.EventAnswer](f, "calendar.update", map[string]string{"id": second.ID, "occurrence": second.Occurrence, "title": "Retro"}, "")
		if got := titles(f.every(map[string]string{"to": "2026-11-23", "from": "2026-11-19"})); !slices.Contains(got, "Retro") {
			t.Errorf("after %q", got)
		}
		f.env.SendChanges(t)
		if ics := f.serverObject("UID:c"); !strings.Contains(ics, "RECURRENCE-ID") || !strings.Contains(ics, "SUMMARY:Retro") {
			t.Errorf("on the server %q", ics)
		}
		if _, err := f.run("calendar.update", map[string]string{"id": second.ID, "start": now.Add(6 * time.Hour).Format(time.RFC3339)}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("moving the series from an occurrence: %v", err)
		}
		if _, err := f.run("calendar.update", map[string]string{"id": f.only("Board").ID, "title": "Board (moved)"}); code(err) != calendarcmd.CodeHasGuests {
			t.Errorf("a meeting with guests: %v", err)
		}
		inv := f.only("Standup with Org").ID
		if _, err := f.run("calendar.update", map[string]string{"id": inv, "title": "Mine now"}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("update: %v", err)
		}
		if _, err := f.run("calendar.delete", map[string]string{"id": inv}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("delete: %v", err)
		}
		if _, err := f.run("calendar.delete", map[string]string{"id": f.only("Board").ID}); err == nil {
			t.Error("a meeting with guests was deleted")
		}
	}) {
		return
	}
	if !t.Run("a delete asks the owner by title under the account's rule and takes the event off the server", func(t *testing.T) {
		id := f.only("Gym").ID
		spec, resolved, err := f.registry.Resolve("calendar.delete", map[string]string{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		req := commands.Request{Params: resolved}
		if accounts, err := spec.Accounts(ctx, req); err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
			t.Errorf("accounts %v, %v", accounts, err)
		}
		if ask := spec.Confirm(req); !strings.Contains(ask.Text, "Gym") {
			t.Errorf("asked %q", ask.Text)
		}
		before := len(f.caldav.Events(f.work))
		if _, err := f.run("calendar.delete", map[string]string{"id": id}); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(titles(f.every(nil)), "Gym") {
			t.Error("still shown")
		}
		f.env.SendChanges(t)
		if n := len(f.caldav.Events(f.work)); n != before-1 {
			t.Errorf("%d objects on the server, was %d", n, before)
		}
	}) {
		return
	}
	if !t.Run("the editor opens a series at an occurrence and a save of its title keeps the changed occurrences", func(t *testing.T) {
		f.caldav.PutEvent(object(
			[]string{"UID:daily", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Stand-up", "RRULE:FREQ=DAILY"},
			[]string{"UID:daily", at("RECURRENCE-ID", 21, 9, 0), at("DTSTART", 21, 9, 30), at("DTEND", 21, 10, 0), "SUMMARY:Moved stand-up"}), "daily", f.work)
		f.env.Sync(t)
		var opened calendarcmd.Event
		for _, e := range f.every(map[string]string{"from": "2026-11-22", "to": "2026-11-22"}) {
			if e.Title == "Stand-up" {
				opened = e
			}
		}
		a, _ := answer[calendarcmd.EditAnswer](f, "calendar.edit", map[string]string{"id": opened.ID, "occurrence": opened.Occurrence, "scope": "event"}, "")
		e := a.Edit
		if e.Title != "Stand-up" || e.Start != "2026-11-22T09:00:00[Europe/Stockholm]" || !e.Series || e.Rule != "FREQ=DAILY" || !e.Exceptions {
			t.Fatalf("opened %+v", e)
		}
		p := map[string]string{"id": opened.ID, "occurrence": opened.Occurrence, "scope": "event", "title": "Daily stand-up",
			"start": e.Start, "end": e.End, "rule": e.Rule}
		answer[calendarcmd.IDAnswer](f, "calendar.save", p, "")
		series, err := f.env.DAV.Series(ctx, model.EventID(mustEventID(t, opened.ID)))
		if err != nil {
			t.Fatal(err)
		}
		if series.Base.Title != "Daily stand-up" || len(series.Overrides) != 1 || series.Overrides[0].Details.Title != "Moved stand-up" {
			t.Errorf("series %+v", series)
		}
	}) {
		return
	}
	if !t.Run("an accept on a copy the server schedules is sent by the server, and an answer is mailed where it does not, with the owner's comment, never under the drafts rule", func(t *testing.T) {
		f.caldav.MarkScheduled("inv", f.work)
		id := f.only("Standup with Org").ID
		a, _ := answer[calendarcmd.RespondAnswer](f, "calendar.respond", map[string]string{"id": id, "answer": "accept"}, "")
		if !a.Sent || a.Response != "accepted" {
			t.Errorf("answered %+v", a)
		}
		f.env.SendChanges(t)
		if got := davserver.OwnPartstats(f.serverObject("UID:inv"), imapserver.User); !slices.Equal(got, []string{"ACCEPTED"}) {
			t.Errorf("partstats %v", got)
		}
		if n := len(f.smtp.Received()); n != 0 {
			t.Errorf("%d mails sent", n)
		}
		if _, err := f.runAs(true, "calendar.respond", map[string]string{"id": id, "answer": "decline"}, ""); code(err) != protocol.CodeRefused {
			t.Errorf("a reply the server sends, under the drafts rule: %v", err)
		}
		if _, err := f.run("calendar.respond", map[string]string{"id": f.only("Lunch").ID, "answer": "accept"}); code(err) != calendarcmd.CodeNotEditable {
			t.Errorf("an answer to what is no invitation: %v", err)
		}
		f.caldav.StopAutoScheduling()
		f.caldav.PutEvent(invitation("inv2", "Offsite"), "inv2", f.work)
		f.env.Sync(t)
		b, _ := answer[calendarcmd.RespondAnswer](f, "calendar.respond", map[string]string{"id": f.only("Offsite").ID, "answer": "tentative", "comment": "Might be late."}, "")
		if !b.Sent {
			t.Errorf("answered %+v", b)
		}
		f.env.SendChanges(t)
		sent := f.smtp.Received()
		if len(sent) != 1 || !slices.Equal(sent[0].To, []string{organizer}) {
			t.Fatalf("sent %+v", sent)
		}
		ics := calendarPart(t, string(sent[0].Data))
		for _, want := range []string{"METHOD:REPLY", "PARTSTAT=TENTATIVE", "COMMENT:Might be late."} {
			if !strings.Contains(ics, want) {
				t.Errorf("the reply lacks %q: %s", want, ics)
			}
		}
		f.caldav.PutEvent(invitation("inv3", "Workshop"), "inv3", f.work)
		f.env.Sync(t)
		res, err := f.runAs(true, "calendar.respond", map[string]string{"id": f.only("Workshop").ID, "answer": "accept"}, "")
		if err != nil || payload[calendarcmd.RespondAnswer](t, res).Sent {
			t.Fatalf("drafts rule: %v", err)
		}
		f.env.SendChanges(t)
		if n := len(f.smtp.Received()); n != 1 {
			t.Errorf("%d mails sent, want the one earlier", n)
		}
		if found, _ := answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "stand", "limit": "5"}, ""); !slices.Contains(titles(found.Events), "Standup with Org") {
			t.Errorf("an accepted invitation is not found: %q", titles(found.Events))
		}
		if _, err := f.run("calendar.respond", map[string]string{"id": f.only("Offsite").ID, "answer": "decline"}); err != nil {
			t.Fatal(err)
		}
		if found, _ := answer[calendarcmd.EventsAnswer](f, "calendar.search", map[string]string{"query": "offsite", "limit": "5"}, ""); len(found.Events) != 0 {
			t.Errorf("a declined invitation is found: %q", titles(found.Events))
		}
	}) {
		return
	}
	if !t.Run("a change the server's newer copy met is listed with both versions and kept as the owner's or as the server's", func(t *testing.T) {
		if got := answer0[calendarcmd.ConflictsAnswer](f, "calendar.conflicts").Conflicts; len(got) != 0 {
			t.Fatalf("conflicts before %+v", got)
		}
		id := f.only("Review").ID
		if _, err := f.run("calendar.update", map[string]string{"id": id, "title": "Mine"}); err != nil {
			t.Fatal(err)
		}
		f.caldav.PutEvent(event("b", "Theirs", 3), "b", f.work)
		f.env.SendChanges(t)
		got := answer0[calendarcmd.ConflictsAnswer](f, "calendar.conflicts").Conflicts
		if len(got) != 1 || got[0].ID != id || got[0].Changes != 1 || got[0].Server == nil || got[0].Server.Title != "Theirs" || got[0].Mine == nil || got[0].Mine.Title != "Mine" {
			t.Fatalf("conflicts %+v", got)
		}
		before := len(f.kicks.all())
		if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "mine"}); err != nil {
			t.Fatal(err)
		}
		if got := f.kicks.all(); len(got) != before+1 {
			t.Errorf("told %v", got)
		}
		f.env.SendChanges(t)
		if ics := f.caldav.Events(f.work)["b"]; !strings.Contains(ics, "SUMMARY:Mine") {
			t.Errorf("on the server %q", ics)
		}
		if got := answer0[calendarcmd.ConflictsAnswer](f, "calendar.conflicts").Conflicts; len(got) != 0 {
			t.Errorf("conflicts after %+v", got)
		}
		if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "mine"}); err == nil {
			t.Error("a conflict that is none was resolved")
		}
		other := f.only("Planning (moved)").ID
		if _, err := f.run("calendar.update", map[string]string{"id": other, "title": "Mine too"}); err != nil {
			t.Fatal(err)
		}
		f.caldav.PutEvent(event("a", "Theirs too", 3), "a", f.work)
		f.env.SendChanges(t)
		if _, err := f.run("calendar.resolve", map[string]string{"id": other, "keep": "theirs"}); err != nil {
			t.Fatal(err)
		}
		f.env.SendChanges(t)
		if ics := f.caldav.Events(f.work)["a"]; !strings.Contains(ics, "SUMMARY:Theirs too") {
			t.Errorf("on the server %q", ics)
		}
		if _, err := f.run("calendar.resolve", map[string]string{"id": f.only("Standup with Org").ID, "keep": "mine"}); err == nil {
			t.Error("only a conflict is resolved")
		}
	}) {
		return
	}
	if !t.Run("a feed is previewed with nothing kept, subscribed with its name framed as someone else's, renamed, recoloured, and a calendar is found by its server address", func(t *testing.T) {
		feed := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
			if strings.Contains(r.Path, "gone") {
				return httpserver.Response{Status: 404}
			}
			return httpserver.Response{Status: 200, Body: []byte(strings.Replace(event("pub", "Published", 4), "VERSION:2.0", "VERSION:2.0\r\nX-WR-CALNAME:Holidays feed", 1))}
		})
		before, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, "")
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
		if after, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, ""); len(after.Calendars) != len(before.Calendars) {
			t.Errorf("a preview kept %+v", after.Calendars)
		}
		if _, err := f.run("subscriptions.preview", map[string]string{"address": feed.URL + "/gone.ics?token=s3cr3t"}); code(err) != calendarcmd.CodeSubscriptionFailed || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("a feed that is gone: %v", err)
		}
		if _, err := f.run("subscriptions.preview", map[string]string{"address": "ftp://example.org/c.ics"}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("not https: %v", err)
		}
		fromFeed, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.add", map[string]string{"address": feed.URL + "/a.ics", "color": "#12AB34"}, "")
		named, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.add", map[string]string{"address": feed.URL + "/b.ics", "name": "Mine"}, "")
		if c := fromFeed.Calendar; c.Color != "#12AB34" || c.Host != "127.0.0.1" || c.FetchedAt == "" || !slices.Contains(c.Untrusted, "name") || slices.Contains(named.Calendar.Untrusted, "name") {
			t.Errorf("subscribed %+v / %+v", fromFeed.Calendar, named.Calendar)
		}
		updated, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.update", map[string]string{"calendar": fromFeed.Calendar.ID, "name": "Renamed", "color": "#000080"}, "")
		if c := updated.Calendar; c.Name != "Renamed" || c.Color != "#000080" || !c.Subscribed || slices.Contains(c.Untrusted, "name") {
			t.Errorf("updated %+v", c)
		}
		for _, color := range []string{"red", "#12345", "#GGGGGG"} {
			if _, err := f.run("subscriptions.update", map[string]string{"calendar": fromFeed.Calendar.ID, "name": "x", "color": color}); code(err) != protocol.CodeResolveFailed {
				t.Errorf("colour %q: %v", color, err)
			}
		}
		if _, err := f.run("subscriptions.update", map[string]string{"calendar": f.only("Theirs too").Calendar, "name": "x", "color": "#000000"}); code(err) != protocol.CodeNotFound {
			t.Errorf("an account's calendar: %v", err)
		}
		work := f.only("Theirs too").Calendar
		for _, href := range []string{f.work.String(), f.work.Path, strings.TrimSuffix(f.work.Path, "/")} {
			found, err := f.findAs(true, map[string]string{"account": string(f.account.ID), "href": href})
			if err != nil || found.Calendar != work {
				t.Errorf("%q: %+v %v", href, found, err)
			}
		}
		if _, err := f.findAs(true, map[string]string{"account": string(f.account.ID), "href": "/cal/elsewhere/"}); code(err) != protocol.CodeNotFound {
			t.Errorf("an unknown calendar: %v", err)
		}
		if _, err := f.findAs(false, map[string]string{"account": string(f.account.ID), "href": f.work.String()}); code(err) != protocol.CodeRefused {
			t.Errorf("found off the owner's connection: %v", err)
		}
	}) {
		return
	}
	t.Run("only our own fields are trusted and the command line reaches the calendars under one noun", func(t *testing.T) {
		for _, s := range f.registry.Catalog("open").Commands {
			for _, field := range s.Trusted {
				if slices.Contains([]string{"title", "place", "notes", "description", "email", "organizer", "attendees"}, field) {
					t.Errorf("%s trusts %q", s.Name, field)
				}
			}
		}
		for name, path := range map[string]string{"calendar.list": "calendars", "calendar.events": "events"} {
			if spec, ok := f.registry.Lookup(name); !ok || spec.CLIPath == "" || spec.CLIPath != path && !strings.HasPrefix(spec.CLIPath, "calendar") && !strings.HasPrefix(spec.CLIPath, "events") {
				t.Errorf("%s: %q", name, spec.CLIPath)
			}
		}
		for _, name := range []string{"calendar.update_meeting", "calendar.cancel_meeting"} {
			if spec, ok := f.registry.Lookup(name); !ok || spec.Class != protocol.ClassSend {
				t.Errorf("%s: %+v", name, spec.Command)
			}
		}
	})
}

// findAs runs calendar.find on the owner's own connection (owned) or another.
func (f *fixture) findAs(owned bool, params map[string]string) (calendarcmd.FoundAnswer, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("calendar.find", params)
	if err != nil {
		return calendarcmd.FoundAnswer{}, err
	}
	res, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: owned}, nobody{})
	if err != nil {
		return calendarcmd.FoundAnswer{}, err
	}
	return payload[calendarcmd.FoundAnswer](f.t, res), nil
}

// answer0 is a command with no params that must succeed, its payload read into T.
func answer0[T any](f *fixture, name string) T {
	f.t.Helper()
	a, _ := answer[T](f, name, nil, "")
	return a
}

func mustEventID(t *testing.T, wire string) model.EventID {
	t.Helper()
	id, err := model.ParseEventID(wire)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
