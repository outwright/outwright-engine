// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/commands"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// An event's times in the zone it is given, kept in it, and an event changed keeping its own.

func zonedAt(zone string, year, month, day, hour, minute int) model.EventTime {
	return model.Zoned(model.CivilTime{Year: year, Month: month, Day: day, Hour: hour, Minute: minute}, zone)
}

// created makes an event with params and is its series' own start and end.
func (f *fixture) created(params map[string]string) (string, model.EventTime, model.EventTime) {
	f.t.Helper()
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create", params, "")
	s := f.series(a.Event.ID)
	if s.Base == nil {
		f.t.Fatalf("no event made of %v", params)
	}
	return a.Event.ID, s.Base.Start, s.Base.End
}

// A wall time is the zone's clock, an instant is turned into the zone's wall time, and the event is
// kept in the zone; with no zone, in the daemon's as before.
func TestANewEventInAZone(t *testing.T) {
	f := newFixture(t)
	f.connect()
	york := "America/New_York"
	if _, start, end := f.created(map[string]string{"title": "Call", "start": "2026-12-01T10:00:00", "zone": york}); start != zonedAt(york, 2026, 12, 1, 10, 0) ||
		end != zonedAt(york, 2026, 12, 1, 11, 0) {
		t.Errorf("wall: %v – %v", start, end)
	}
	if _, start, _ := f.created(map[string]string{"title": "Call", "start": "2026-12-01T15:00:00Z", "zone": york}); start != zonedAt(york, 2026, 12, 1, 10, 0) {
		t.Errorf("instant: %v", start)
	}
	if _, start, _ := f.created(map[string]string{"title": "Call", "start": "2026-12-01T10:00:00"}); start != zonedAt(sthlm, 2026, 12, 1, 10, 0) {
		t.Errorf("no zone: %v", start)
	}
}

// london is an event at 10:00 in London on 2 December 2026.
func (f *fixture) london() string {
	f.t.Helper()
	f.caldav.PutEvent(object(nil, []string{"UID:london", "DTSTART;TZID=Europe/London:20261202T100000",
		"DTEND;TZID=Europe/London:20261202T110000", "SUMMARY:London"}), "london", f.work)
	f.connect()
	for _, e := range f.events(map[string]string{"from": "2026-12-02", "to": "2026-12-02"}) {
		if e.Title == "London" {
			return e.ID
		}
	}
	f.t.Fatal("no London event")
	return ""
}

// An event changed without a zone keeps its own: the wall time given is its zone's clock.
func TestAnEventKeepsItsZone(t *testing.T) {
	f := newFixture(t)
	id := f.london()
	if _, err := f.run("calendar.update", map[string]string{"id": id, "start": "2026-12-02T11:00:00"}); err != nil {
		t.Fatal(err)
	}
	if b := f.series(id).Base; b == nil || b.Start != zonedAt("Europe/London", 2026, 12, 2, 11, 0) || b.End != zonedAt("Europe/London", 2026, 12, 2, 12, 0) {
		t.Errorf("kept %+v", b)
	}
}

// A zone alone keeps the clock and moves the event into the zone, as the editor's zone picker.
func TestAZoneAloneKeepsTheClock(t *testing.T) {
	f := newFixture(t)
	id := f.london()
	if _, err := f.run("calendar.update", map[string]string{"id": id, "zone": "Asia/Tokyo"}); err != nil {
		t.Fatal(err)
	}
	if b := f.series(id).Base; b == nil || b.Start != zonedAt("Asia/Tokyo", 2026, 12, 2, 10, 0) || b.End != zonedAt("Asia/Tokyo", 2026, 12, 2, 11, 0) {
		t.Errorf("kept %+v", b)
	}
}

// A zone no one knows, and a zone for an all-day event, are refused, naming zone.
func TestZoneRefusals(t *testing.T) {
	f := newFixture(t)
	f.connect()
	for _, params := range []map[string]string{
		{"title": "Call", "start": "2026-12-01T10:00:00", "zone": "Mars/Base"},
		{"title": "Trip", "start": "2026-12-01", "zone": sthlm},
	} {
		_, err := f.run("calendar.create", params)
		if code(err) != protocol.CodeResolveFailed || faultParam(err) != "zone" {
			t.Errorf("%v: %v", params, err)
		}
	}
}

// faultParam is the param a failure names; "" when it names none.
func faultParam(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Param
	}
	return ""
}
