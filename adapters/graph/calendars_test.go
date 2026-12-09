// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
)

const eventCreateID = "0d9c7a52-5a8b-4a8e-9bb3-6b0d2f7c1e44"

// weeklySeries is a weekly series on Mondays at 08:00 UTC from 2026-03-02, ten times.
func weeklySeries() map[string]any {
	return map[string]any{
		"subject": "Standup", "start": map[string]any{"dateTime": "2026-03-02T08:00:00.0000000", "timeZone": "UTC"},
		"end":                   map[string]any{"dateTime": "2026-03-02T08:15:00.0000000", "timeZone": "UTC"},
		"originalStartTimeZone": "W. Europe Standard Time",
		"recurrence": map[string]any{
			"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"},
			"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 10},
		},
	}
}

func singleEvent() map[string]any {
	return map[string]any{
		"subject": "Lunch", "body": map[string]any{"contentType": "text", "content": "At noon"},
		"start": map[string]any{"dateTime": "2026-03-04T11:00:00.0000000", "timeZone": "UTC"},
		"end":   map[string]any{"dateTime": "2026-03-04T12:00:00.0000000", "timeZone": "UTC"},
	}
}

func utc(t testing.TB, text string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func cal(id string) Calendar { return Calendar{ID: id, CanEdit: true} }

func TestCalendarsAreListedWithColourAndRights(t *testing.T) {
	server, client, _ := withGraph(t)
	main := server.AddCalendar(graphserver.Calendar{Name: "Calendar", Color: "#2f6fdb", Default: true})
	shared := server.AddCalendar(graphserver.Calendar{Name: "Holidays", ReadOnly: true})
	calendars, err := client.Calendars(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Calendar{
		{ID: main, Name: "Calendar", Color: 0x2F6FDB, HasColor: true, CanEdit: true, IsDefault: true},
		{ID: shared, Name: "Holidays"},
	}
	if !reflect.DeepEqual(calendars, want) {
		t.Errorf("got %+v", calendars)
	}
	if calendars[0].Path() != "me/calendars/"+main {
		t.Errorf("path %q", calendars[0].Path())
	}
}

func TestTheCalendarViewSendsTheWindow(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	series := server.PutEvent(jsonOf(t, weeklySeries()), home)
	stubs, err := client.CalendarView(context.Background(), cal(home), utc(t, "2026-03-01T00:00:00Z"), utc(t, "2026-03-15T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	var singles []string
	occurrences := 0
	for _, s := range stubs {
		if s.Type == "singleInstance" {
			singles = append(singles, s.ID)
		}
		if s.SeriesID == series {
			occurrences++
		}
	}
	if !reflect.DeepEqual(singles, []string{single}) || occurrences != 2 {
		t.Errorf("singles %v, %d occurrences", singles, occurrences)
	}
	asked := queryOf(t, server, "calendarView")
	if asked.Get("startDateTime") != "2026-03-01T00:00:00Z" || asked.Get("endDateTime") != "2026-03-15T00:00:00Z" {
		t.Errorf("window %v", asked)
	}
	selected := strings.Split(asked.Get("$select"), ",")
	slices.Sort(selected)
	if !reflect.DeepEqual(selected, []string{"changeKey", "id", "seriesMasterId", "type"}) {
		t.Errorf("select %v", selected)
	}
}

func TestAChangeKeyAloneIsAskedFor(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	series := server.PutEvent(jsonOf(t, weeklySeries()), home)
	if key, ok, err := client.ChangeKey(context.Background(), series); key != "ck1" || !ok || err != nil {
		t.Errorf("%q %v %v", key, ok, err)
	}
	if asked := queryOf(t, server, "events/"+series); asked.Get("$select") != "id,changeKey" {
		t.Errorf("select %q", asked.Get("$select"))
	}
	if _, ok, err := client.ChangeKey(context.Background(), "nope"); ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
}

func TestASeriesExpandsExceptionsAndAsksForCancelled(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	series := server.PutEvent(jsonOf(t, weeklySeries()), home)
	server.CancelOccurrence(series, "2026-03-09")
	server.AddException(series, utc(t, "2026-03-16T08:00:00Z"), jsonOf(t, map[string]any{"subject": "Moved"}))
	held, ok, err := client.Series(context.Background(), series)
	if err != nil || !ok || held.ID != series || held.ETag != `W/"ck1"` {
		t.Fatalf("%+v %v %v", held, ok, err)
	}
	o := object(t, held.Data)
	if !reflect.DeepEqual(o["cancelledOccurrences"], []any{"OID." + series + ".2026-03-09"}) {
		t.Errorf("cancelled %v", o["cancelledOccurrences"])
	}
	exceptions, _ := o["exceptionOccurrences"].([]any)
	if len(exceptions) != 1 || exceptions[0].(map[string]any)["subject"] != "Moved" {
		t.Errorf("exceptions %v", exceptions)
	}
	asked := queryOf(t, server, "events/"+series)
	if !slices.Contains(strings.Split(asked.Get("$select"), ","), "cancelledOccurrences") ||
		!strings.HasPrefix(asked.Get("$expand"), "exceptionOccurrences") {
		t.Errorf("asked %v", asked)
	}
}

func TestBodiesAreAskedAsText(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	if _, _, err := client.Event(context.Background(), single); err != nil {
		t.Fatal(err)
	}
	all := server.Requests()
	if got := all[len(all)-1].Header.Get("Prefer"); got != `outlook.body-content-type="text"` {
		t.Errorf("prefer %q", got)
	}
}

func TestAMissingEventIsNone(t *testing.T) {
	_, client, _ := withGraph(t)
	_, ok1, err1 := client.Event(context.Background(), "nope")
	_, ok2, err2 := client.Series(context.Background(), "nope")
	if ok1 || ok2 || err1 != nil || err2 != nil {
		t.Errorf("%v %v %v %v", ok1, ok2, err1, err2)
	}
}

func TestACreateCarriesTheMarkerAndTransactionID(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	made, err := client.CreateEvent(context.Background(), map[string]any{"subject": "New"}, eventCreateID, cal(home))
	if err != nil {
		t.Fatal(err)
	}
	var sent graphserver.Request
	for _, r := range server.Requests() {
		if r.Method == "POST" {
			sent = r
		}
	}
	body := object(t, sent.Body)
	if body["transactionId"] != eventCreateID {
		t.Errorf("transaction %v", body["transactionId"])
	}
	props, _ := body["singleValueExtendedProperties"].([]any)
	if len(props) != 1 || props[0].(map[string]any)["id"] != CreateMarkerID || props[0].(map[string]any)["value"] != eventCreateID {
		t.Errorf("marker %v", props)
	}
	if !strings.HasPrefix(sent.Path, "/v1.0/me/calendars/"+home+"/events") {
		t.Errorf("path %q", sent.Path)
	}
	if made.ID == "" || made.ETag == "" {
		t.Errorf("made %+v", made)
	}
}

func TestFindEventFiltersOnTheMarker(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	server.PutEvent(jsonOf(t, singleEvent()), home)
	made, err := client.CreateEvent(context.Background(), map[string]any{"subject": "New"}, eventCreateID, cal(home))
	if err != nil {
		t.Fatal(err)
	}
	if found, ok, err := client.FindEvent(context.Background(), eventCreateID, cal(home)); !ok || err != nil || found.ID != made.ID {
		t.Errorf("%+v %v %v", found, ok, err)
	}
	if _, ok, err := client.FindEvent(context.Background(), "11111111-2222-3333-4444-555555555555", cal(home)); ok || err != nil {
		t.Errorf("%v %v", ok, err)
	}
}

func TestACreateIDThatIsNotAUUIDIsRefused(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	if _, _, err := client.FindEvent(context.Background(), "x' or 1 eq 1", cal(home)); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
	if _, err := client.CreateEvent(context.Background(), map[string]any{}, "x'", cal(home)); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestAnUpdateSendsIfMatch(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	updated, err := client.UpdateEvent(context.Background(), single, map[string]any{"subject": "Dinner"}, `W/"ck1"`)
	if err != nil || updated.ETag != `W/"ck2"` {
		t.Fatalf("%+v %v", updated, err)
	}
	if _, err := client.UpdateEvent(context.Background(), single, map[string]any{"subject": "Late"}, `W/"ck1"`); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("got %v", err)
	}
}

func TestDeletingAGoneEventIsDone(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	for range 2 {
		if err := client.DeleteEvent(context.Background(), single, `W/"ck1"`); err != nil {
			t.Fatal(err)
		}
	}
	if len(server.AllEventsJSON()) != 0 {
		t.Error("still there")
	}
}

func TestTheInstancesOfADay(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	series := server.PutEvent(jsonOf(t, weeklySeries()), home)
	found, err := client.Instances(context.Background(), series, utc(t, "2026-03-09T00:00:00Z"), utc(t, "2026-03-10T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || !found[0].OriginalStart.Equal(utc(t, "2026-03-09T08:00:00Z")) || found[0].ID != "occ."+series+".2026-03-09" {
		t.Errorf("got %+v", found)
	}
}

// An answer goes to the event's action with the organiser told, and a comment only when there is one.
func TestAnAnswerIsPostedToItsAction(t *testing.T) {
	server, client, _ := withGraph(t)
	home := server.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	single := server.PutEvent(jsonOf(t, singleEvent()), home)
	if err := client.Respond(context.Background(), single, AnswerTentativelyAccept, true, "Maybe"); err != nil {
		t.Fatal(err)
	}
	sent := lastRequest(t, server, "/tentativelyAccept")
	if body := object(t, sent.Body); body["sendResponse"] != true || body["comment"] != "Maybe" {
		t.Errorf("body %v", body)
	}
	if err := client.Respond(context.Background(), single, AnswerAccept, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := object(t, lastRequest(t, server, "/accept").Body)["comment"]; ok {
		t.Error("an empty comment was sent")
	}
}

func TestEventJSONIsReadAsGraphSendsIt(t *testing.T) {
	if !WantsResponse([]byte(`{}`)) || WantsResponse([]byte(`{"responseRequested":false}`)) || !WantsResponse([]byte(`nope`)) {
		t.Error("responseRequested")
	}
	at, ok := Instant("2026-03-02T08:00:00.1234567Z")
	if !ok || !at.Equal(time.Date(2026, 3, 2, 8, 0, 0, 123456700, time.UTC)) {
		t.Errorf("%v %v", at, ok)
	}
	for _, bad := range []any{"2026-03-02T08:00:00", 7, strings.Repeat("9", 41)} {
		if _, ok := Instant(bad); ok {
			t.Errorf("%v read", bad)
		}
	}
	if _, ok := ParseEvent([]byte(`{"id":"e"}`)); ok {
		t.Error("an event without an ETag was read")
	}
}
