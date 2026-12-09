// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// sameNames are two accounts' calendars and books, one of each name in both.
var sameNames = map[string]protocol.Event{
	"accounts.list":  ok(twoAccounts),
	"calendar.list":  ok(`{"calendars":[{"id":"c1","account":"a1","name":"Family"},{"id":"c2","account":"a1","name":"Shared"},{"id":"c3","account":"a2","name":"Shared"}]}`),
	"contacts.books": ok(`{"books":[{"id":"b1","account":"a1","name":"Friends"},{"id":"b2","account":"a2","name":"Clients"}]}`),
}

// Calendars and address books are taken as overview names them, by name or by id, and reach the
// daemon as ids (#153).
func TestCalendarsAndBooksAreTakenByName(t *testing.T) {
	cs, d := openSession(t, sameNames)
	call(t, cs, "find_events", map[string]any{"calendars": []string{"family", "c3"}})
	call(t, cs, "find_contacts", map[string]any{"books": []string{"Friends", "Clients"}})
	if s := d.sentTo("calendar.events"); len(s) != 1 || s[0].Params["calendars"] != "c1,c3" {
		t.Errorf("events %v", s)
	}
	if s := d.sentTo("contacts.list"); len(s) != 1 || s[0].Params["books"] != "b1,b2" {
		t.Errorf("contacts %v", s)
	}
}

// A name that is no calendar's, or that two calendars share, is refused with what it matched; the
// daemon is not asked.
func TestANameMatchingNoneOrTwoIsRefused(t *testing.T) {
	cs, d := openSession(t, sameNames)
	none := call(t, cs, "find_events", map[string]any{"calendars": []string{"Holidays"}})
	two := call(t, cs, "find_events", map[string]any{"calendars": []string{"Shared"}})
	if !none.IsError || !two.IsError {
		t.Fatalf("not refused: %s / %s", text(none), text(two))
	}
	if out := text(two); !strings.Contains(out, "c2") || !strings.Contains(out, "c3") {
		t.Errorf("the calendars it matched are not named: %s", out)
	}
	if s := d.sentTo("calendar.events"); len(s) != 0 {
		t.Errorf("the daemon was asked: %v", s)
	}
}
