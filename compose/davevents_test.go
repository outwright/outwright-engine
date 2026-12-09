// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// What a calendar or contacts sync changed reaches the clients as protocol.md's calendar and
// contacts broadcasts: ids as opaque wire text, never content. A subscribed calendar's events
// belong to no account.
func TestCalendarAndContactsEventsAreBroadcast(t *testing.T) {
	b := &caught{}
	e := davEvents{to: b}
	e.Calendar("a1", []model.EventID{3}, nil, []model.EventID{4, 5}, []model.CalendarID{1, 2})
	e.Calendar("", nil, []model.EventID{9}, nil, []model.CalendarID{7})
	e.Contacts("a1", nil, []model.ContactID{12}, nil)
	if len(b.events) != 3 || len(b.sticky) != 0 {
		t.Fatalf("%d broadcasts, %d kept", len(b.events), len(b.sticky))
	}
	want := []struct {
		kind    string
		payload map[string]any
	}{
		{"calendar", map[string]any{"account": "a1", "added": []any{"e3"}, "changed": []any{}, "removed": []any{"e4", "e5"},
			"calendars": []any{"k1", "k2"}}},
		{"calendar", map[string]any{"added": []any{}, "changed": []any{"e9"}, "removed": []any{}, "calendars": []any{"k7"}}},
		{"contacts", map[string]any{"account": "a1", "added": []any{}, "changed": []any{"c12"}, "removed": []any{}}},
	}
	for i, w := range want {
		var got map[string]any
		if b.events[i].Type != w.kind || json.Unmarshal(b.events[i].Payload, &got) != nil || !reflect.DeepEqual(got, w.payload) {
			t.Errorf("%d: %s %s, want %s %v", i, b.events[i].Type, b.events[i].Payload, w.kind, w.payload)
		}
	}
}

// A sync that changed more than a broadcast carries says so, and the client lists them instead.
func TestALongListIsCutAndSaysSo(t *testing.T) {
	b := &caught{}
	ids := make([]model.EventID, maxBroadcastIDs+1)
	for i := range ids {
		ids[i] = model.EventID(i + 1)
	}
	davEvents{to: b}.Calendar("a1", ids, nil, nil, nil)
	var got struct {
		Added []string `json:"added"`
		More  bool     `json:"more"`
	}
	if json.Unmarshal(b.events[0].Payload, &got) != nil || len(got.Added) != maxBroadcastIDs || !got.More {
		t.Errorf("%d ids, more %v", len(got.Added), got.More)
	}
}

// The zone the calendar is laid out in is the system's as it is now, not as it was when the daemon
// started (time.Local never moves).
func TestTheSystemZoneIsReadAgain(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	if z := systemZone(); z.String() != "America/New_York" {
		t.Fatalf("got %s", z)
	}
	t.Setenv("TZ", "Asia/Tokyo")
	if z := systemZone(); z.String() != "Asia/Tokyo" {
		t.Fatalf("got %s", z)
	}
	t.Setenv("TZ", "Not/AZone")
	if z := systemZone(); z == nil {
		t.Fatal("no zone")
	}
}
