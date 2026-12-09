// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// unfolded is a calendar object with its folded lines joined (RFC 5545 › 3.1).
func unfolded(ics string) string { return strings.ReplaceAll(ics, "\r\n ", "") }

// mailed is each mail the fake SMTP server got: to whom, and its calendar part's METHOD.
func (f *fixture) mailed() map[string][]string {
	f.t.Helper()
	out := map[string][]string{}
	for _, m := range f.smtp.Received() {
		ics := unfolded(calendarPart(f.t, string(m.Data)))
		method := ""
		for _, line := range strings.Split(ics, "\r\n") {
			if v, ok := strings.CutPrefix(line, "METHOD:"); ok {
				method = v
			}
		}
		for _, to := range m.To {
			out[to] = append(out[to], method)
		}
	}
	return out
}

// A meeting made here is the account's, with its guests; where the server does not schedule, each
// guest is mailed the invitation.
func TestAMeetingMadeHereInvitesItsGuestsByMail(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	start := now.Add(3 * time.Hour)
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Review",
		"start": start.Format(time.RFC3339), "guests": "Bo <bo@example.org>; cy@example.org, " + imapserver.User}, "")
	if a.Event.Organizer == nil || a.Event.Organizer.Email != imapserver.User || len(a.Event.Attendees) != 2 {
		t.Fatalf("made %+v", a.Event)
	}
	if got := f.kicks.all(); !slices.Equal(got, []model.AccountID{f.account.ID}) {
		t.Errorf("told %v", got)
	}
	f.env.SendChanges(t)
	ics := unfolded(f.serverObject("SUMMARY:Review"))
	for _, want := range []string{"ORGANIZER", imapserver.User, "bo@example.org", "cy@example.org"} {
		if !strings.Contains(ics, want) {
			t.Errorf("the server's copy lacks %q: %s", want, ics)
		}
	}
	got := f.mailed()
	if len(got) != 2 || !slices.Equal(got["bo@example.org"], []string{"REQUEST"}) || !slices.Equal(got["cy@example.org"], []string{"REQUEST"}) {
		t.Errorf("mailed %v", got)
	}
}

// Where the server schedules, it invites the guests itself: nothing is mailed from here.
func TestAMeetingMadeOnAServerThatSchedulesMailsNothing(t *testing.T) {
	f := newFixture(t)
	f.connect()
	answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Review",
		"start": now.Add(3 * time.Hour).Format(time.RFC3339), "guests": "bo@example.org"}, "")
	f.env.SendChanges(t)
	if ics := unfolded(f.serverObject("SUMMARY:Review")); !strings.Contains(ics, "bo@example.org") {
		t.Errorf("on the server %q", ics)
	}
	if n := len(f.smtp.Received()); n != 0 {
		t.Errorf("%d mails sent", n)
	}
}

// A meeting needs a guest, each an address, a hundred at most.
func TestAMeetingsGuestsAreChecked(t *testing.T) {
	f := newFixture(t)
	f.connect()
	var many []string
	for i := range 101 {
		many = append(many, fmt.Sprintf("g%03d@example.org", i))
	}
	for _, guests := range []string{"", imapserver.User, "not an address", strings.Join(many, ",")} {
		_, err := f.run("calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z", "guests": guests})
		if code(err) != protocol.CodeResolveFailed {
			t.Errorf("%.40q: %v", guests, err)
		}
	}
	if got := f.events(nil); len(got) != 0 {
		t.Errorf("made %+v", got)
	}
}

// A meeting rescheduled with a guest invited and one taken off: the guests it keeps and the new
// one are sent the update, the one taken off a cancellation.
func TestAMeetingChangedTellsItsGuests(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(meeting("m", "Board", 4, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:dee@example.org"), "m", f.work)
	f.connect()
	moved := now.Add(6 * time.Hour)
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.update_meeting", map[string]string{"id": f.only("Board").ID,
		"start": moved.Format(time.RFC3339), "invite": "cy@example.org", "uninvite": "BO@example.org"}, "")
	if a.Event.Start != moved.UTC().Format(time.RFC3339) || a.Event.End != moved.Add(time.Hour).UTC().Format(time.RFC3339) {
		t.Errorf("changed %+v", a.Event)
	}
	var emails []string
	for _, g := range a.Event.Attendees {
		emails = append(emails, g.Email)
	}
	if slices.Sort(emails); !slices.Equal(emails, []string{"cy@example.org", "dee@example.org", imapserver.User}) {
		t.Errorf("attendees %q", emails)
	}
	f.env.SendChanges(t)
	if ics := unfolded(f.serverObject("UID:m")); strings.Contains(ics, "bo@example.org") || !strings.Contains(ics, "cy@example.org") {
		t.Errorf("on the server %q", ics)
	}
	got := f.mailed()
	if !slices.Equal(got["cy@example.org"], []string{"REQUEST"}) || !slices.Equal(got["dee@example.org"], []string{"REQUEST"}) ||
		!slices.Equal(got["bo@example.org"], []string{"CANCEL"}) || len(got) != 3 {
		t.Errorf("mailed %v", got)
	}
}

// Only a meeting the owner organises is changed this way; an event without guests, given none, is
// changed with calendar.update; a guest taken off must be one.
func TestOnlyTheOwnersMeetingIsChangedAsAMeeting(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.caldav.PutEvent(event("p", "Lunch", 2), "p", f.work)
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Planning").ID, "title": "Mine"}); code(err) != calendarcmd.CodeNotEditable {
		t.Errorf("an invitation: %v", err)
	}
	if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Lunch").ID, "title": "Long lunch"}); code(err) != calendarcmd.CodeNoGuests {
		t.Errorf("no guests: %v", err)
	}
	if _, err := f.run("calendar.update_meeting", map[string]string{"id": f.only("Board").ID, "uninvite": "zed@example.org"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("not a guest: %v", err)
	}
	if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": f.only("Lunch").ID}); code(err) != calendarcmd.CodeNoGuests {
		t.Errorf("cancel without guests: %v", err)
	}
	if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": f.only("Planning").ID}); code(err) != calendarcmd.CodeNotEditable {
		t.Errorf("cancel an invitation: %v", err)
	}
}

// An event without guests becomes a meeting when guests are invited to it.
func TestInvitingToAnEventMakesItAMeeting(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(event("p", "Lunch", 2), "p", f.work)
	f.connect()
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.update_meeting", map[string]string{"id": f.only("Lunch").ID, "invite": "bo@example.org"}, "")
	if a.Event.Organizer == nil || a.Event.Organizer.Email != imapserver.User {
		t.Errorf("changed %+v", a.Event)
	}
	f.env.SendChanges(t)
	if got := f.mailed(); len(got) != 1 || !slices.Equal(got["bo@example.org"], []string{"REQUEST"}) {
		t.Errorf("mailed %v", got)
	}
}

// A meeting cancelled is cancelled for its guests, then deleted, here and on the server.
func TestAMeetingCancelledTellsItsGuests(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	res, err := f.run("calendar.cancel_meeting", map[string]string{"id": f.only("Board").ID})
	if err != nil {
		t.Fatal(err)
	}
	if a := payload[calendarcmd.DeleteAnswer](t, res); a.ID == "" {
		t.Errorf("answered %+v", a)
	}
	if got := f.events(nil); len(got) != 0 {
		t.Errorf("still shown %+v", got)
	}
	f.env.SendChanges(t)
	if n := len(f.caldav.Events(f.work)); n != 0 {
		t.Errorf("%d objects on the server", n)
	}
	if got := f.mailed(); len(got) != 1 || !slices.Equal(got["bo@example.org"], []string{"CANCEL"}) {
		t.Errorf("mailed %v", got)
	}
}

// One occurrence of a series meeting cancelled: its guests are sent the series without it (as
// the app tells them), and the others stay.
func TestOneOccurrenceOfAMeetingIsCancelled(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(meeting("s", "Weekly", 5, "RRULE:FREQ=DAILY;COUNT=3"), "s", f.work)
	f.connect()
	second := f.events(nil)[1]
	if _, err := f.run("calendar.cancel_meeting", map[string]string{"id": second.ID, "occurrence": second.Occurrence}); err != nil {
		t.Fatal(err)
	}
	if got := f.events(nil); len(got) != 2 {
		t.Errorf("left %+v", got)
	}
	f.env.SendChanges(t)
	if ics := f.serverObject("UID:s"); !strings.Contains(ics, "EXDATE") {
		t.Errorf("on the server %q", ics)
	}
	sent := f.smtp.Received()
	if len(sent) != 1 || !slices.Equal(sent[0].To, []string{"bo@example.org"}) {
		t.Fatalf("sent %+v", sent)
	}
	if ics := calendarPart(t, string(sent[0].Data)); !strings.Contains(ics, "METHOD:REQUEST") || !strings.Contains(ics, "EXDATE") {
		t.Errorf("the cancellation %s", ics)
	}
}

// Under the drafts rule a meeting command changes nothing: what is kept here would drift from
// what the guests were told.
func TestUnderTheDraftsRuleAMeetingCommandIsRefused(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	id := f.only("Board").ID
	for _, c := range []struct {
		name   string
		params map[string]string
	}{
		{"calendar.create_meeting", map[string]string{"title": "Review", "start": now.Add(3 * time.Hour).Format(time.RFC3339), "guests": "bo@example.org"}},
		{"calendar.update_meeting", map[string]string{"id": id, "title": "Board (moved)"}},
		{"calendar.cancel_meeting", map[string]string{"id": id}},
	} {
		if _, err := f.runAs(true, c.name, c.params, ""); code(err) != protocol.CodeRefused {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if got := titles(f.events(nil)); !slices.Equal(got, []string{"Board"}) {
		t.Errorf("events %q", got)
	}
	f.env.SendChanges(t)
	if n := len(f.smtp.Received()); n != 0 {
		t.Errorf("%d mails sent", n)
	}
}

// The meeting commands are sends of the account the meeting is in, so the gate applies that
// account's send rule (a never rule refuses them).
func TestTheMeetingCommandsAreSendsOfTheMeetingsAccount(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	id := f.only("Board").ID
	for name, params := range map[string]map[string]string{
		"calendar.create_meeting": {"title": "Review", "start": "2026-11-20T10:00:00Z", "guests": "bo@example.org"},
		"calendar.update_meeting": {"id": id, "title": "Board (moved)"},
		"calendar.cancel_meeting": {"id": id},
	} {
		spec, resolved, err := f.registry.Resolve(name, params)
		if err != nil {
			t.Fatal(err)
		}
		if spec.Class != protocol.ClassSend {
			t.Errorf("%s is %s", name, spec.Class)
		}
		req := commands.Request{Params: resolved}
		if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if accounts, err := spec.Accounts(ctx, req); err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
			t.Errorf("%s: accounts %v, %v", name, accounts, err)
		}
	}
}

type meetingReport struct {
	Title       string   `json:"title"`
	Occurrence  bool     `json:"occurrence"`
	Start       string   `json:"start"`
	End         string   `json:"end"`
	StartBefore string   `json:"start_before"`
	EndBefore   string   `json:"end_before"`
	Guests      int      `json:"guests"`
	Invited     []string `json:"invited"`
	Uninvited   []string `json:"uninvited"`
	Repeats     bool     `json:"repeats"`
	Dropped     int      `json:"dropped"`
}

// Each meeting command's question names the meeting, the time it moves from and to, how many
// guests are sent it, and who is invited and taken off.
func TestTheMeetingQuestionsSayWhoIsTold(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(meeting("m", "Board", 4, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:dee@example.org"), "m", f.work)
	f.connect()
	id := f.only("Board").ID
	made, _ := askOf[meetingReport](f, "calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z",
		"guests": "bo@example.org, cy@example.org"}, false)
	if made.Title != "Review" || made.Guests != 2 || !slices.Equal(made.Invited, []string{"bo@example.org", "cy@example.org"}) ||
		made.Start != "2026-11-20T10:00:00Z" {
		t.Errorf("create %+v", made)
	}
	before := now.Add(4 * time.Hour).UTC().Format(time.RFC3339)
	changed, _ := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": id, "start": "2026-11-20T10:00:00Z",
		"invite": "cy@example.org", "uninvite": "bo@example.org"}, false)
	if changed.Title != "Board" || changed.Guests != 2 || changed.StartBefore != before || changed.Start != "2026-11-20T10:00:00Z" ||
		changed.End != "2026-11-20T11:00:00Z" || !slices.Equal(changed.Invited, []string{"cy@example.org"}) ||
		!slices.Equal(changed.Uninvited, []string{"bo@example.org"}) {
		t.Errorf("update %+v", changed)
	}
	renamed, _ := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": id, "title": "Board (moved)"}, false)
	if renamed.Title != "Board (moved)" || renamed.StartBefore != "" || renamed.Start != "" || renamed.Guests != 2 {
		t.Errorf("a new title %+v", renamed)
	}
	cancelled, _ := askOf[meetingReport](f, "calendar.cancel_meeting", map[string]string{"id": id}, false)
	if cancelled.Title != "Board" || cancelled.Guests != 2 || cancelled.Occurrence {
		t.Errorf("cancel %+v", cancelled)
	}
}

// A meeting's question says its times as the owner reads them, in the local zone, never as the
// report's UTC times.
func TestTheMeetingQuestionsSayLocalTimes(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(meeting("m", "Board", 4, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:dee@example.org"), "m", f.work)
	f.connect()
	id := f.only("Board").ID
	start := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	local := protocol.Span(start, start.Add(time.Hour), false, now, stockholm)
	was := protocol.Span(now.Add(4*time.Hour), now.Add(5*time.Hour), false, now, stockholm)
	_, made := askOf[meetingReport](f, "calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z",
		"guests": "bo@example.org"}, false)
	_, moved := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": id, "start": "2026-11-20T10:00:00Z"}, false)
	_, cancelled := askOf[meetingReport](f, "calendar.cancel_meeting", map[string]string{"id": id}, false)
	for name, c := range map[string]struct {
		ask  protocol.Ask
		says []string
	}{"create": {made, []string{local}}, "update": {moved, []string{was, local}}, "cancel": {cancelled, []string{was}}} {
		for _, s := range c.says {
			if !strings.Contains(c.ask.Text, s) {
				t.Errorf("%s: %q does not say %q", name, c.ask.Text, s)
			}
		}
		if strings.Contains(c.ask.Text, "Z ") || strings.Contains(c.ask.Text, ":00Z") {
			t.Errorf("%s: %q says a UTC time", name, c.ask.Text)
		}
	}
}

// A repeating meeting is made in its zone, its guests mailed an invitation that repeats, and the
// owner's question says it repeats.
func TestARepeatingMeetingIsMade(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	params := map[string]string{"title": "Review", "start": "2026-11-27T10:00:00", "zone": sthlm, "repeat": "weekly on tuesday, 10 times",
		"guests": "bo@example.org"}
	if asked, _ := askOf[meetingReport](f, "calendar.create_meeting", params, false); !asked.Repeats {
		t.Errorf("the question %+v", asked)
	}
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", params, "")
	r := f.series(a.Event.ID).Rule
	if r == nil || r.Count == nil || *r.Count != 10 || len(r.ByDay) != 1 || r.ByDay[0].Weekday != 2 {
		t.Fatalf("rule %+v", r)
	}
	if got := f.starts(a.Event.ID, "2026-11-27", "2027-03-01"); len(got) != 10 || got[0].Format(time.DateOnly) != "2026-12-01" {
		t.Errorf("occurrences %v", got)
	}
	f.env.SendChanges(t)
	mails := f.smtp.Received()
	if len(mails) != 1 || !strings.Contains(unfolded(calendarPart(t, string(mails[0].Data))), "RRULE:") {
		t.Errorf("mailed %d, none an invitation that repeats", len(mails))
	}
}

// A whole repeating meeting moves, its guests sent the update once.
func TestAMeetingSeriesMoves(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-12-01T10:00:00",
		"zone": sthlm, "repeat": "weekly, 3 times", "guests": "bo@example.org"}, "")
	f.env.SendChanges(t)
	if _, err := f.run("calendar.update_meeting", map[string]string{"id": a.Event.ID, "start": "2026-12-01T14:00:00"}); err != nil {
		t.Fatal(err)
	}
	for _, at := range f.starts(a.Event.ID, "2026-12-01", "2026-12-31") {
		if at.Hour() != 14 {
			t.Errorf("occurrence %v", at)
		}
	}
	f.env.SendChanges(t)
	if got := f.mailed()["bo@example.org"]; !slices.Equal(got, []string{"REQUEST", "REQUEST"}) {
		t.Errorf("mailed %v", got)
	}
}

// A change of a meeting series that drops its occurrences changed one by one says how many in
// the owner's question.
func TestAMeetingSeriesChangeSaysWhatItDrops(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connect()
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-12-01T10:00:00",
		"zone": sthlm, "repeat": "weekly, 3 times", "guests": "bo@example.org"}, "")
	second := f.starts(a.Event.ID, "2026-12-08", "2026-12-08")
	if len(second) != 1 {
		t.Fatalf("second %v", second)
	}
	var occurrence string
	for _, e := range f.events(map[string]string{"from": "2026-12-08", "to": "2026-12-08"}) {
		occurrence = e.Occurrence
	}
	if _, err := f.run("calendar.update_meeting", map[string]string{"id": a.Event.ID, "occurrence": occurrence, "start": "2026-12-08T11:00:00"}); err != nil {
		t.Fatal(err)
	}
	asked, _ := askOf[meetingReport](f, "calendar.update_meeting", map[string]string{"id": a.Event.ID, "start": "2026-12-01T14:00:00",
		"drop_changes": protocol.BoolYes}, false)
	if asked.Dropped != 1 {
		t.Errorf("the question %+v", asked)
	}
}
