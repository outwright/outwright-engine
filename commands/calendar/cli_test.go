// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/protocol"
)

// use is the command a failure points to instead; "" when it points to none.
func use(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Use
	}
	return ""
}

// param is the command's param by name, and whether it declares one.
func param(t *testing.T, cmd protocol.Command, name string) protocol.Param {
	t.Helper()
	i := slices.IndexFunc(cmd.Params, func(p protocol.Param) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("%s has no %s", cmd.Name, name)
	}
	return cmd.Params[i]
}

// The command line reaches the calendar under a person's words, and the meeting commands only
// through the event commands that route to them.
func TestTheCalendarsCommandLinePaths(t *testing.T) {
	f := newFixture(t)
	for name, path := range map[string]string{
		"calendar.event": "event show", "calendar.respond": "event answer", "calendar.search": "events search",
		"calendar.default": "calendars default", "subscriptions.update": "calendars edit", "calendar.reminder": "event reminder",
		"calendar.remove_cancelled": "event remove", "calendar.retry_reply": "event resend",
		"calendar.create_meeting": "", "calendar.update_meeting": "", "calendar.cancel_meeting": "", "calendar.resolve_meeting": "",
	} {
		spec, ok := f.registry.Lookup(name)
		if !ok {
			t.Errorf("%s is not catalogued", name)
			continue
		}
		if spec.CLIPath != path {
			t.Errorf("%s: path %q, want %q", name, spec.CLIPath, path)
		}
	}
}

// An event with guests is a meeting: the command line runs the meeting command in its place,
// when guests are given or when the event command refuses a meeting, and the meeting command is
// one the registry has.
func TestTheEventCommandsRouteMeetingsToTheMeetingCommands(t *testing.T) {
	f := newFixture(t)
	for name, want := range map[string]protocol.CLIRoute{
		"calendar.create":  {Given: "guests", Command: "calendar.create_meeting"},
		"calendar.update":  {OnCode: calendarcmd.CodeHasGuests, Command: "calendar.update_meeting"},
		"calendar.delete":  {OnCode: calendarcmd.CodeHasGuests, Command: "calendar.cancel_meeting"},
		"calendar.resolve": {OnCode: calendarcmd.CodeHasGuests, Command: "calendar.resolve_meeting"},
	} {
		spec, _ := f.registry.Lookup(name)
		if !slices.Contains(spec.CLIRoutes, want) {
			t.Errorf("%s routes %+v", name, spec.CLIRoutes)
		}
		if _, ok := f.registry.Lookup(want.Command); !ok {
			t.Errorf("%s routes to %s, which is not catalogued", name, want.Command)
		}
		if want.Given != "" {
			param(t, spec.Command, want.Given)
		}
	}
}

// An event made with guests is a meeting, made by the meeting command: calendar.create refuses
// it, points to that command and makes nothing.
func TestAnEventWithGuestsIsMadeAsAMeeting(t *testing.T) {
	f := newFixture(t)
	f.connect()
	_, err := f.run("calendar.create", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z", "guests": "bo@example.org"})
	if code(err) != calendarcmd.CodeHasGuests || use(err) != "calendar.create_meeting" {
		t.Errorf("got %v (use %q)", err, use(err))
	}
	if got := f.events(nil); len(got) != 0 {
		t.Errorf("made %+v", got)
	}
}

// A refusal that another command does points to it rather than naming it.
func TestARefusalPointsToTheCommandThatDoesIt(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.caldav.PutEvent(event("p", "Lunch", 2), "p", f.work)
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	planning, lunch, board := f.only("Planning").ID, f.only("Lunch").ID, f.only("Board").ID
	for _, c := range []struct {
		name   string
		params map[string]string
		use    string
	}{
		{"calendar.update", map[string]string{"id": board, "title": "Board (moved)"}, "calendar.update_meeting"},
		{"calendar.update", map[string]string{"id": planning, "title": "Mine"}, "calendar.respond"},
		{"calendar.delete", map[string]string{"id": board}, "calendar.cancel_meeting"},
		{"calendar.delete", map[string]string{"id": planning}, "calendar.respond"},
		{"calendar.reminder", map[string]string{"id": lunch, "minutes": "15"}, "calendar.update"},
		{"calendar.update_meeting", map[string]string{"id": lunch, "title": "Long lunch"}, "calendar.update"},
		{"calendar.update_meeting", map[string]string{"id": planning, "title": "Mine"}, "calendar.respond"},
		{"calendar.cancel_meeting", map[string]string{"id": lunch}, "calendar.delete"},
		{"calendar.create_meeting", map[string]string{"title": "Review", "start": "2026-11-20T10:00:00Z", "guests": ""}, "calendar.create"},
	} {
		if _, err := f.run(c.name, c.params); use(err) != c.use {
			t.Errorf("%s %v: %v (use %q), want use %q", c.name, c.params, err, use(err), c.use)
		}
	}
}

// Resolving a meeting's conflict as a change points to the meeting's resolve, and the other way.
func TestAConflictsRefusalPointsToTheOtherResolve(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	guests := []string{"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User,
		"ATTENDEE;RSVP=TRUE:mailto:bo@example.org"}
	f.caldav.PutEvent(event("m", "Review", 3, guests...), "m", f.work)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	review, standup := f.only("Review").ID, f.only("Standup").ID
	f.conflicted("m", review, "calendar.update_meeting", "Mine", guests...)
	f.conflicted("a", standup, "calendar.update", "Mine")
	if _, err := f.run("calendar.resolve", map[string]string{"id": review, "keep": "mine"}); use(err) != "calendar.resolve_meeting" {
		t.Errorf("a meeting's: %v (use %q)", err, use(err))
	}
	if _, err := f.run("calendar.resolve_meeting", map[string]string{"id": standup}); use(err) != "calendar.resolve" {
		t.Errorf("an event's: %v (use %q)", err, use(err))
	}
}

// The events' options read as a person says them: one repeatable --calendar that takes a name,
// --location, --with, the guests' answers by --guests all.
func TestTheEventOptionsAtTheCommandLine(t *testing.T) {
	f := newFixture(t)
	events, _ := f.registry.Lookup("calendar.events")
	if p := param(t, events.Command, "calendar"); !p.CLIHidden {
		t.Error("calendar.events offers the single calendar beside the list")
	}
	if p := param(t, events.Command, "calendars"); p.CLIName != "calendar" || !p.Repeat || p.Of != protocol.OfCalendar {
		t.Errorf("calendars: %+v", p)
	}
	if p := param(t, events.Command, "people"); p.CLIName != "with" {
		t.Errorf("people: %+v", p)
	}
	for _, name := range []string{"calendar.create", "calendar.update", "calendar.create_meeting", "calendar.update_meeting"} {
		spec, _ := f.registry.Lookup(name)
		if p := param(t, spec.Command, "place"); p.CLIName != "location" {
			t.Errorf("%s place: %+v", name, p)
		}
		if p := param(t, spec.Command, "reminder"); p.Unit != protocol.UnitMinutes {
			t.Errorf("%s reminder: %+v", name, p)
		}
	}
	for _, name := range []string{"calendar.create", "calendar.create_meeting", "calendar.default", "subscriptions.update"} {
		spec, _ := f.registry.Lookup(name)
		if p := param(t, spec.Command, "calendar"); p.Of != protocol.OfCalendar {
			t.Errorf("%s calendar: %+v", name, p)
		}
	}
	event, _ := f.registry.Lookup("calendar.event")
	if p := param(t, event.Command, "attendees"); p.CLIName != "guests" {
		t.Errorf("attendees: %+v", p)
	}
	respond, _ := f.registry.Lookup("calendar.respond")
	if p := param(t, respond.Command, "answer"); p.Positional != 2 {
		t.Errorf("answer: %+v", p)
	}
	if p := param(t, respond.Command, "send"); p.CLIName != "reply" || p.CLIOff != "no-reply" {
		t.Errorf("send: %+v", p)
	}
	resolve, _ := f.registry.Lookup("calendar.resolve")
	if p := param(t, resolve.Command, "keep"); p.CLIChoices["server"] != "theirs" {
		t.Errorf("keep: %+v", p)
	}
	meetingNew, _ := f.registry.Lookup("calendar.create_meeting")
	if p := param(t, meetingNew.Command, "from"); p.CLIName != "as" {
		t.Errorf("from: %+v", p)
	}
	meetingEdit, _ := f.registry.Lookup("calendar.update_meeting")
	if p := param(t, meetingEdit.Command, "invite"); p.CLIName != "add-guest" {
		t.Errorf("invite: %+v", p)
	}
	if p := param(t, meetingEdit.Command, "uninvite"); p.CLIName != "remove-guest" {
		t.Errorf("uninvite: %+v", p)
	}
	subscribe, _ := f.registry.Lookup("subscriptions.add")
	if p := param(t, subscribe.Command, "address"); !p.Secret {
		t.Error("a subscription's address is no longer secret")
	}
}

// A delete the command would refuse (a meeting with guests, an invitation) fails in its Prepare,
// before the gate asks anything, and points to the command that does it; a plain event prepares,
// and Run deletes it with what Prepare made.
func TestADeleteRefusesAMeetingBeforeTheOwnerIsAsked(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(invitation("inv", "Planning"), "inv", f.work)
	f.caldav.PutEvent(event("p", "Lunch", 2), "p", f.work)
	f.caldav.PutEvent(meeting("m", "Board", 4), "m", f.work)
	f.connect()
	planning, lunch, board := f.only("Planning").ID, f.only("Lunch").ID, f.only("Board").ID
	spec, _ := f.registry.Lookup("calendar.delete")
	if spec.Prepare == nil {
		t.Fatal("calendar.delete has no Prepare")
	}
	for id, want := range map[string][2]string{
		board:    {calendarcmd.CodeHasGuests, "calendar.cancel_meeting"},
		planning: {calendarcmd.CodeNotEditable, "calendar.respond"},
	} {
		_, resolved, err := f.registry.Resolve("calendar.delete", map[string]string{"id": id})
		if err != nil {
			t.Fatal(err)
		}
		_, err = spec.Prepare(ctx, commands.Request{Params: resolved})
		if code(err) != want[0] || use(err) != want[1] {
			t.Errorf("%s: %v (use %q), want %v", id, err, use(err), want)
		}
	}
	_, resolved, err := f.registry.Resolve("calendar.delete", map[string]string{"id": lunch})
	if err != nil {
		t.Fatal(err)
	}
	req := commands.Request{Params: resolved}
	if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
		t.Fatalf("a plain event: %v", err)
	}
	if _, err := spec.Run(ctx, req, nobody{}); err != nil {
		t.Fatal(err)
	}
	if got := f.events(nil); slices.ContainsFunc(got, func(e calendarcmd.Event) bool { return e.Title == "Lunch" }) {
		t.Errorf("still shown %+v", got)
	}
}
