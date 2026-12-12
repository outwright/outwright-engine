// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// Events, used every day, and the calendars, set up once, are groups of their own: each group's
// help lists its own commands and not the other's, and the overview names both.
func TestEventsAndCalendarsAreGroupsOfTheirOwn(t *testing.T) {
	_, out, _ := runCLI(t, composed(t), "events", "--help")
	if !lineWith(out, "event new") || !lineWith(out, "events search") || lineWith(out, "calendars subscribe") {
		t.Errorf("events:\n%s", out)
	}
	_, out, _ = runCLI(t, composed(t), "calendars", "--help")
	if !lineWith(out, "calendars subscribe") || !lineWith(out, "calendars default") || lineWith(out, "event new") {
		t.Errorf("calendars:\n%s", out)
	}
	_, out, _ = runCLI(t, composed(t))
	groups := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); strings.HasPrefix(line, "  ") && len(fields) > 0 {
			groups[fields[0]] = true
		}
	}
	if !groups["events"] || !groups["calendars"] || groups["calendar"] {
		t.Errorf("overview:\n%s", out)
	}
}

// calendarDaemon answers the calendars, the accounts and one command's answer.
func calendarDaemon(name, payload string) *fakeConn {
	f := answering(name, payload)
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "accounts.list", Class: protocol.ClassRead, Read: true, Available: true},
		protocol.Command{Name: "calendar.list", Class: protocol.ClassRead, Read: true, Available: true})
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		switch req.Command {
		case "accounts.list":
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"accounts":[{"id":"acct-7f3e","name":"Work","address":"me@example.org"}]}`)}
		case "calendar.list":
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"calendars":[{"id":"k376","account":"acct-7f3e","name":"Team","color":"#000000","default":true}]}`)}
		}
		return inner(req)
	}
	return f
}

const meetingPayload = `{"event":{"id":"e402","calendar":"k376","account":"acct-7f3e","start":"2026-12-01T16:00:00Z",
 "end":"2026-12-01T18:55:00Z","title":"Beer","place":"The pub","status":"confirmed","show_as":"busy","invitation":true,
 "response":"accepted","reminder":15,"notes":"First line\nSecond line","organizer":{"email":"org@example.org"},
 "attendees":[{"email":"me@example.org","response":"accepted","role":"REQ-PARTICIPANT"},
  {"name":"Bo Ek","email":"bo@example.org","response":"needsAction","role":"OPT-PARTICIPANT"}],
 "rule":"FREQ=WEEKLY;COUNT=3;BYDAY=TU","repeat":"weekly on tuesday, 3 times","series":true,"occurrence":"20261201T160000Z"}}`

// An event is shown as a person reads it: its calendar by name, its account by address, the
// start before the end, its notes in their own lines, its repeat in words and each guest's answer
// in words, never the codes the protocol carries.
func TestAnEventIsShownAsAPersonReadsIt(t *testing.T) {
	for _, command := range []string{"calendar.event", "calendar.create", "calendar.update"} {
		code, out, _ := runCLI(t, calendarDaemon(command, meetingPayload), "x")
		if code != exitDone || !strings.Contains(out, "Team") || !strings.Contains(out, "me@example.org") ||
			!lineWith(out, "weekly on tuesday, 3 times") || !lineWith(out, "First line") || !lineWith(out, "Second line") ||
			lineWith(out, "First line", "Second line") || !lineWith(out, "Bo Ek", "bo@example.org") {
			t.Errorf("%s: exit %d:\n%s", command, code, out)
		}
		for _, code := range []string{"k376", "acct-7f3e", "FREQ=", "needsAction", "REQ-PARTICIPANT", "zone_offset"} {
			if strings.Contains(out, code) {
				t.Errorf("%s: %q shown:\n%s", command, code, out)
			}
		}
		// The CLI shows times in the machine's zone, so the expected ones are read in it too.
		from := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC).In(time.Local).Format("15:04")
		to := time.Date(2026, 12, 1, 18, 55, 0, 0, time.UTC).In(time.Local).Format("15:04")
		if start, end := strings.Index(out, from), strings.Index(out, to); start < 0 || end < start {
			t.Errorf("%s: the start is not before the end:\n%s", command, out)
		}
	}
}

// A search's events are the list's rows: one line each, without their notes.
func TestASearchsEventsAreRows(t *testing.T) {
	_, out, _ := runCLI(t, calendarDaemon("calendar.search", `{"events":[{"id":"e1","calendar":"k376","start":"2025-03-04T09:00:00Z",
	 "end":"2025-03-04T10:00:00Z","title":"Dentist","place":"Clinic","status":"confirmed","show_as":"busy","notes":"Bring the card"}]}`), "x")
	if !lineWith(out, "e1", "2025-03-04", "Dentist", "Clinic") || strings.Contains(out, "Bring the card") || strings.Contains(out, "k376") {
		t.Errorf("search:\n%s", out)
	}
}

// The calendars say whose each is, by address, and which new events go in.
func TestTheCalendarsSayWhoseAndWhichIsTheDefault(t *testing.T) {
	_, out, _ := runCLI(t, calendarDaemon("calendar.list", ""), "x")
	if !lineWith(out, "k376", "Team", "me@example.org", "default") || strings.Contains(out, "acct-7f3e") {
		t.Errorf("calendars:\n%s", out)
	}
}

// One person in two address books is one row naming both accounts: the same name and an address
// or number in common. Two of one name with nothing in common are two people.
func TestOnePersonIsOneRow(t *testing.T) {
	f := accountsAnswering("contacts.search", `{"contacts":[
	 {"id":"c1","account":"acct-7f3e","name":"Dan Berg","emails":[{"value":"dan@example.org"}]},
	 {"id":"c2","account":"acct-9a9a","name":"Dan Berg","emails":[{"value":"DAN@example.org"}],"phones":[{"value":"070 1"}]},
	 {"id":"c3","account":"acct-7f3e","name":"Dan Berg","phones":[{"value":"+46 8 1"}]}]}`)
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		e := inner(req)
		if req.Command == "contacts.search" {
			e.Answer = "3 contacts."
		}
		return e
	}
	_, out, _ := runCLI(t, f, "x")
	rows := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Dan Berg") {
			rows++
		}
	}
	if rows != 2 || !strings.Contains(out, "2 contacts") || !lineWith(out, "c1", "c2", "Dan Berg") || !lineWith(out, "c3", "Dan Berg") {
		t.Errorf("%d rows:\n%s", rows, out)
	}
}
