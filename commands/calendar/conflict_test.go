// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/protocol"
)

// conflicted changes the event to title here, has the server change it to "Theirs" meanwhile, and
// sends the change: the server answers 412 and the owner's change is held as a conflict.
func (f *fixture) conflicted(uid, id, command, title string, extra ...string) {
	f.t.Helper()
	if _, err := f.run(command, map[string]string{"id": id, "title": title}); err != nil {
		f.t.Fatal(err)
	}
	f.caldav.PutEvent(event(uid, "Theirs", 3, extra...), uid, f.work)
	f.env.SendChanges(f.t)
}

func (f *fixture) conflicts() []calendarcmd.Conflict {
	f.t.Helper()
	a, _ := answer[calendarcmd.ConflictsAnswer](f, "calendar.conflicts", nil, "")
	return a.Conflicts
}

// A change the server's newer copy met is listed with both versions; keeping the owner's sends it
// again, and the conflict goes.
func TestAConflictedEventIsListedAndKeptAsTheOwners(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Standup").ID
	if got := f.conflicts(); len(got) != 0 {
		t.Fatalf("conflicts before %+v", got)
	}
	f.conflicted("a", id, "calendar.update", "Mine")
	got := f.conflicts()
	if len(got) != 1 || got[0].ID != id || got[0].Changes != 1 || got[0].Server == nil || got[0].Server.Title != "Theirs" ||
		got[0].Mine == nil || got[0].Mine.Title != "Mine" {
		t.Fatalf("conflicts %+v", got)
	}
	before := len(f.kicks.all())
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "mine"}); err != nil {
		t.Fatal(err)
	}
	if got := f.kicks.all(); len(got) != before+1 || got[len(got)-1] != f.account.ID {
		t.Errorf("told %v", got)
	}
	f.env.SendChanges(t)
	if ics := f.caldav.Events(f.work)["a"]; !strings.Contains(ics, "SUMMARY:Mine") {
		t.Errorf("on the server %q", ics)
	}
	if got := f.conflicts(); len(got) != 0 {
		t.Errorf("conflicts after %+v", got)
	}
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "mine"}); code(err) != calendarcmd.CodeNoConflict {
		t.Errorf("resolved twice: %v", err)
	}
}

// Keeping the server's version drops the owner's change: the server's copy stays.
func TestAConflictedEventKeptAsTheServersStaysTheServers(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Standup").ID
	f.conflicted("a", id, "calendar.update", "Mine")
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "theirs"}); err != nil {
		t.Fatal(err)
	}
	f.env.SendChanges(t)
	if ics := f.caldav.Events(f.work)["a"]; !strings.Contains(ics, "SUMMARY:Theirs") {
		t.Errorf("on the server %q", ics)
	}
	if got := f.conflicts(); len(got) != 0 {
		t.Errorf("conflicts after %+v", got)
	}
	if got := f.only("Theirs"); got.ID != id {
		t.Errorf("shown %+v", got)
	}
}

// Applying again a held change of the owner's meeting tells its guests, so it is a send: refused
// as a change, refused under the drafts rule, and done by calendar.resolve_meeting, whose question
// names the guests it tells. Keeping the server's version mails no one and stays a change.
func TestApplyingAMeetingsConflictAgainIsASend(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	guests := []string{"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User,
		"ATTENDEE;RSVP=TRUE:mailto:bo@example.org"}
	f.caldav.PutEvent(event("m", "Review", 3, guests...), "m", f.work)
	f.connect()
	id := f.only("Review").ID
	f.conflicted("m", id, "calendar.update_meeting", "Mine", guests...)
	if n := len(f.smtp.Received()); n != 0 {
		t.Fatalf("%d mails before the conflict was resolved", n)
	}
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "mine"}); code(err) != calendarcmd.CodeHasGuests {
		t.Errorf("as a change: %v", err)
	}
	if _, err := f.runAs(true, "calendar.resolve_meeting", map[string]string{"id": id}, ""); code(err) != protocol.CodeRefused {
		t.Errorf("under drafts: %v", err)
	}
	if len(f.conflicts()) != 1 {
		t.Fatal("the conflict went with a refusal")
	}
	spec, resolved, err := f.registry.Resolve("calendar.resolve_meeting", map[string]string{"id": id})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Class != protocol.ClassSend {
		t.Errorf("class %s", spec.Class)
	}
	if ask := spec.Confirm(commands.Request{Params: resolved}); !strings.Contains(ask.Text, "Mine") || !strings.Contains(ask.Text, "1 guest") {
		t.Errorf("asked %q", ask.Text)
	}
	if _, err := f.run("calendar.resolve_meeting", map[string]string{"id": id}); err != nil {
		t.Fatal(err)
	}
	f.env.SendChanges(t)
	if ics := f.caldav.Events(f.work)["m"]; !strings.Contains(ics, "SUMMARY:Mine") {
		t.Errorf("on the server %q", ics)
	}
	if got := f.mailed(); !slices.Equal(got["bo@example.org"], []string{"REQUEST"}) {
		t.Errorf("mailed %v", got)
	}
}

// Keeping the server's version of a meeting tells no one.
func TestDiscardingAMeetingsConflictMailsNoOne(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	guests := []string{"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User,
		"ATTENDEE;RSVP=TRUE:mailto:bo@example.org"}
	f.caldav.PutEvent(event("m", "Review", 3, guests...), "m", f.work)
	f.connect()
	id := f.only("Review").ID
	f.conflicted("m", id, "calendar.update_meeting", "Mine", guests...)
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "theirs"}); err != nil {
		t.Fatal(err)
	}
	f.env.SendChanges(t)
	if n := len(f.smtp.Received()); n != 0 {
		t.Errorf("%d mails", n)
	}
	if len(f.conflicts()) != 0 {
		t.Error("the conflict stayed")
	}
	if _, err := f.run("calendar.resolve_meeting", map[string]string{"id": id}); code(err) != calendarcmd.CodeNoConflict {
		t.Errorf("no conflict left: %v", err)
	}
}

// An event without a conflict has none to resolve; one without guests is not a meeting's.
func TestOnlyAConflictIsResolved(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Standup", 3), "a", f.work)
	f.connect()
	id := f.only("Standup").ID
	if _, err := f.run("calendar.resolve", map[string]string{"id": id, "keep": "theirs"}); code(err) != calendarcmd.CodeNoConflict {
		t.Errorf("no conflict: %v", err)
	}
	f.conflicted("a", id, "calendar.update", "Mine")
	if _, err := f.run("calendar.resolve_meeting", map[string]string{"id": id}); code(err) != calendarcmd.CodeNoGuests {
		t.Errorf("no guests: %v", err)
	}
	if _, err := f.run("calendar.resolve", map[string]string{"id": "e999", "keep": "mine"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such event: %v", err)
	}
}
