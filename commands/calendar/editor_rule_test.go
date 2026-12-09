// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"strings"
	"testing"
	"time"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The editor's repeat and zone come from the engine: the rule in parts beside its text, saved from
// either, and the event's zone as an IANA name whatever its TZID.

// newSeries is a save's params for a new event on November 20 at 9 in Stockholm.
func newSeries(rule map[string]string) map[string]string {
	p := map[string]string{"title": "Series", "start": "2026-11-20T09:00:00[Europe/Stockholm]", "end": "2026-11-20T10:00:00[Europe/Stockholm]"}
	for k, v := range rule {
		p[k] = v
	}
	return p
}

func TestEditAnswersTheRuleInParts(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil, []string{"UID:fortnight", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Fortnightly",
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,FR;UNTIL=20261231T225959Z"}), "fortnight", f.work)
	f.connect()
	e := f.edit(f.on(f.seriesID("Fortnightly"), 20), "event")
	r := e.RuleParts
	if r == nil {
		t.Fatalf("no rule in parts: %+v", e)
	}
	until, ok := r.Until.Instant(nil, nil)
	if r.Freq != model.Weekly || r.Interval != 2 || len(r.ByDay) != 2 || r.ByDay[0].Weekday != 1 || r.ByDay[1].Weekday != 5 ||
		r.Until == nil || !ok || until.Unix() != 1798757999 {
		t.Errorf("parts %+v", *r)
	}
	if e.Rule == "" {
		t.Error("the rule's text is still given, for an older app")
	}
}

func TestSaveTakesTheRuleInParts(t *testing.T) {
	f := newFixture(t)
	f.connect()
	parts := `{"freq":"WEEKLY","interval":2,"count":4,"byDay":[{"weekday":5,"ordinal":0}],"weekStart":1}`
	a, err := f.run("calendar.save", newSeries(map[string]string{"rule_parts": parts}))
	if err != nil {
		t.Fatal(err)
	}
	id := payload[calendarcmd.IDAnswer](t, a).ID
	if s := f.series(id); s.Rule == nil || s.Rule.String() != "FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=FR" {
		t.Errorf("rule %+v", s.Rule)
	}
	check := map[string]string{"calendar": f.calendarNamed("Work").ID, "rule_parts": parts, "start": "2026-11-20T09:00:00[Europe/Stockholm]"}
	if h, err := f.run("calendar.rule_check", check); err != nil || !payload[calendarcmd.HoldsAnswer](t, h).Holds {
		t.Errorf("rule_check in parts: %v", err)
	}
	for _, bad := range []string{`{"freq":"MINUTELY"}`, `{"freq":`, `[1]`, `{"freq":"DAILY","until":{"kind":"date","wall":{"year":2026,"month":13,"day":1}}}`} {
		if _, err := f.run("calendar.save", newSeries(map[string]string{"rule_parts": bad})); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestSaveTakesTheRuleAsText(t *testing.T) {
	f := newFixture(t)
	f.connect()
	a, err := f.run("calendar.save", newSeries(map[string]string{"rule": "FREQ=WEEKLY;BYDAY=FR"}))
	if err != nil {
		t.Fatal(err)
	}
	if s := f.series(payload[calendarcmd.IDAnswer](t, a).ID); s.Rule == nil || s.Rule.String() != "FREQ=WEEKLY;BYDAY=FR" {
		t.Errorf("rule %+v", s.Rule)
	}
	check := map[string]string{"calendar": f.calendarNamed("Work").ID, "rule": "FREQ=DAILY", "start": "2026-11-20T09:00:00[Europe/Stockholm]"}
	if _, err := f.run("calendar.rule_check", check); err != nil {
		t.Errorf("rule_check as text: %v", err)
	}
}

func TestEditResolvesAWindowsZone(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil, []string{"UID:windows", "DTSTART;TZID=W. Europe Standard Time:20261120T090000",
		"DTEND;TZID=W. Europe Standard Time:20261120T100000", "SUMMARY:From Exchange"}), "windows", f.work)
	f.caldav.PutEvent(object(nil, []string{"UID:iana", at("DTSTART", 20, 11, 0), at("DTEND", 20, 12, 0), "SUMMARY:From CalDAV"}),
		"iana", f.work)
	f.connect()
	if e := f.edit(f.on(f.seriesID("From Exchange"), 20), "event"); e.Zone != "Europe/Berlin" {
		t.Errorf("Windows zone: %q", e.Zone)
	}
	if e := f.edit(f.on(f.seriesID("From CalDAV"), 20), "event"); e.Zone != sthlm {
		t.Errorf("IANA zone: %q", e.Zone)
	}
}

// An event whose TZID is a Windows name opens with its times in the IANA zone that name resolves
// to (the sync reads it so), and a time moved there saves the instant it names, in that zone.
func TestAWindowsZonedEventEditsInItsIANAZone(t *testing.T) {
	f := newFixture(t)
	const windows = "W. Europe Standard Time"
	f.caldav.PutEvent(object(nil, []string{"UID:windows", "DTSTART;TZID=" + windows + ":20261120T090000",
		"DTEND;TZID=" + windows + ":20261120T100000", "SUMMARY:From Exchange"}), "windows", f.work)
	f.connect()
	e := f.on(f.seriesID("From Exchange"), 20)
	edit := f.edit(e, "event")
	if edit.Start != "2026-11-20T09:00:00[Europe/Berlin]" || edit.End != "2026-11-20T10:00:00[Europe/Berlin]" {
		t.Fatalf("edit times %q – %q", edit.Start, edit.End)
	}
	id := f.save(e, "event", form(edit), map[string]string{"start": "2026-11-20T10:00:00[Europe/Berlin]", "end": "2026-11-20T11:00:00[Europe/Berlin]"})
	b := f.series(id).Base
	if b == nil {
		t.Fatal("no event saved")
	}
	if b.Start != zonedAt("Europe/Berlin", 2026, 11, 20, 10, 0) || b.End != zonedAt("Europe/Berlin", 2026, 11, 20, 11, 0) {
		t.Errorf("saved %+v – %+v", b.Start, b.End)
	}
	if at, ok := b.Start.Instant(time.UTC, nil); !ok || !at.Equal(time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("instant %v", at)
	}
	f.env.SendChanges(t)
	if ics := f.serverObject("UID:windows"); !strings.Contains(ics, "DTSTART;TZID=Europe/Berlin:20261120T100000") ||
		!strings.Contains(ics, "TZID:Europe/Berlin") {
		t.Errorf("on the server %q", ics)
	}
}

func TestAnEventReadAloneGivesTheRuleInParts(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(nil, []string{"UID:thrice", at("DTSTART", 20, 9, 0), at("DTEND", 20, 10, 0), "SUMMARY:Thrice",
		"RRULE:FREQ=DAILY;COUNT=3"}), "thrice", f.work)
	f.connect()
	e := f.on(f.seriesID("Thrice"), 20)
	got, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": e.ID, "occurrence": e.Occurrence}, "")
	if r := got.Event.RuleParts; r == nil || r.Freq != model.Daily || r.Count == nil || *r.Count != 3 {
		t.Errorf("parts %+v", r)
	}
}

// ownZone is a VTIMEZONE named tzid with Central European time's rules (CET, CEST from the last
// Sunday of March to the last of October).
func ownZone(tzid string) []string {
	return []string{"BEGIN:VTIMEZONE", "TZID:" + tzid,
		"BEGIN:DAYLIGHT", "DTSTART:19810329T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU", "END:DAYLIGHT",
		"BEGIN:STANDARD", "DTSTART:19961027T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU", "END:STANDARD",
		"END:VTIMEZONE"}
}

// oddZone is a VTIMEZONE named tzid at a fixed +05:17, which no IANA zone keeps.
func oddZone(tzid string) []string {
	return []string{"BEGIN:VTIMEZONE", "TZID:" + tzid, "BEGIN:STANDARD", "DTSTART:19700101T000000",
		"TZOFFSETFROM:+0517", "TZOFFSETTO:+0517", "END:STANDARD", "END:VTIMEZONE"}
}

// A zone only the object defines opens in the IANA zone whose clock it keeps, the one its TZID
// names when it ends with one; a save that leaves the times keeps the object's own TZID.
func TestAnObjectsOwnZoneOpensInTheIANAZoneItMatches(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(object(ownZone("/example.org/tzone/Europe/Berlin"), []string{"UID:named", "DTSTART;TZID=/example.org/tzone/Europe/Berlin:20261120T090000",
		"DTEND;TZID=/example.org/tzone/Europe/Berlin:20261120T100000", "SUMMARY:Named zone"}), "named", f.work)
	f.caldav.PutEvent(object(ownZone("Custom Central"), []string{"UID:custom", "DTSTART;TZID=Custom Central:20261120T090000",
		"DTEND;TZID=Custom Central:20261120T100000", "SUMMARY:Custom zone"}), "custom", f.work)
	f.connect()
	if e := f.edit(f.on(f.seriesID("Named zone"), 20), "event"); e.Zone != "Europe/Berlin" || e.Start != "2026-11-20T09:00:00[Europe/Berlin]" {
		t.Errorf("named: %q %q", e.Zone, e.Start)
	}
	opened := f.on(f.seriesID("Custom zone"), 20)
	e := f.edit(opened, "event")
	loc, err := time.LoadLocation(e.Zone)
	if err != nil || e.Start != "2026-11-20T09:00:00["+e.Zone+"]" {
		t.Fatalf("custom: %q %q", e.Zone, e.Start)
	}
	if _, off := time.Date(2026, 7, 1, 12, 0, 0, 0, loc).Zone(); off != 7200 {
		t.Errorf("%s keeps another clock", e.Zone)
	}
	f.save(opened, "event", form(e), map[string]string{"title": "Custom zone renamed"})
	f.env.SendChanges(t)
	if ics := f.serverObject("UID:custom"); !strings.Contains(ics, "DTSTART;TZID=Custom Central:20261120T090000") || !strings.Contains(ics, "TZID:Custom Central") {
		t.Errorf("on the server %q", ics)
	}
}

// A zone only the object defines that no IANA zone matches opens as UTC instants; a save keeps the
// event in its own zone, untouched or moved.
func TestAnObjectsOwnZoneWithNoMatchOpensInUTC(t *testing.T) {
	f := newFixture(t)
	const odd = "Odd Standard Time"
	f.caldav.PutEvent(object(oddZone(odd), []string{"UID:odd", "DTSTART;TZID=" + odd + ":20261120T090000",
		"DTEND;TZID=" + odd + ":20261120T100000", "SUMMARY:Odd zone"}), "odd", f.work)
	f.connect()
	opened := f.on(f.seriesID("Odd zone"), 20)
	e := f.edit(opened, "event")
	if e.Zone != "" || e.Start != "2026-11-20T03:43:00Z" || e.End != "2026-11-20T04:43:00Z" {
		t.Fatalf("opened %q %q – %q", e.Zone, e.Start, e.End)
	}
	f.save(opened, "event", form(e), map[string]string{"title": "Odd zone renamed"})
	f.env.SendChanges(t)
	if ics := f.serverObject("UID:odd"); !strings.Contains(ics, "DTSTART;TZID="+odd+":20261120T090000") || !strings.Contains(ics, "TZID:"+odd) {
		t.Errorf("untouched, on the server %q", ics)
	}
	id := f.save(f.on(f.seriesID("Odd zone renamed"), 20), "event", form(f.edit(f.on(f.seriesID("Odd zone renamed"), 20), "event")),
		map[string]string{"start": "2026-11-20T04:43:00Z", "end": "2026-11-20T05:43:00Z"})
	if b := f.series(id).Base; b == nil || b.Start != zonedAt(odd, 2026, 11, 20, 10, 0) || b.End != zonedAt(odd, 2026, 11, 20, 11, 0) {
		t.Errorf("moved %+v", b)
	}
}
