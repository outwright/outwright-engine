// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The tests of Tests/OutwrightDAVTests/ICalendarTests.swift.

func ics(lines ...string) []byte { return []byte(strings.Join(lines, "\r\n") + "\r\n") }

func mustRead(t *testing.T, data []byte) Component {
	t.Helper()
	c, err := Read(data)
	if err != nil {
		t.Fatalf("reading: %v", err)
	}
	return c
}

func named(c Component, name string) []Component {
	var out []Component
	for _, child := range c.Components {
		if child.Name == name {
			out = append(out, child)
		}
	}
	return out
}

func names(list []Component) []string {
	var out []string
	for _, c := range list {
		out = append(out, c.Name)
	}
	return out
}

func TestReadsAnEventWithAnAlarmAndATimeZone(t *testing.T) {
	calendar := mustRead(t, ics(
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
		"BEGIN:VTIMEZONE", "TZID:Europe/Stockholm",
		"BEGIN:STANDARD", "DTSTART:19701025T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "END:STANDARD",
		"BEGIN:DAYLIGHT", "DTSTART:19700329T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "END:DAYLIGHT",
		"END:VTIMEZONE",
		"BEGIN:VEVENT", "UID:a1@example.org", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
		"SUMMARY:Möte\\, med Bo",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM",
		"END:VEVENT", "END:VCALENDAR"))
	if calendar.Name != "VCALENDAR" {
		t.Fatalf("name %q", calendar.Name)
	}
	events := named(calendar, "VEVENT")
	if len(events) != 1 {
		t.Fatalf("%d events", len(events))
	}
	event := events[0]
	if s, _ := event.First("SUMMARY"); s.Text() != "Möte, med Bo" {
		t.Errorf("summary %q", s.Text())
	}
	if d, _ := event.First("DTSTART"); d.Param("TZID") != "Europe/Stockholm" {
		t.Errorf("tzid %q", d.Param("TZID"))
	}
	if n := len(named(event, "VALARM")); n != 1 {
		t.Errorf("%d alarms", n)
	}
	zones := named(calendar, "VTIMEZONE")
	if len(zones) != 1 || !slices.Equal(names(zones[0].Components), []string{"STANDARD", "DAYLIGHT"}) {
		t.Errorf("zones %+v", zones)
	}
}

func TestReadsASeriesWithOverrides(t *testing.T) {
	calendar := mustRead(t, ics(
		"BEGIN:VCALENDAR", "VERSION:2.0",
		"BEGIN:VEVENT", "UID:s@example.org", "DTSTART:20261109T090000Z", "RRULE:FREQ=WEEKLY", "END:VEVENT",
		"BEGIN:VEVENT", "UID:s@example.org", "RECURRENCE-ID:20261116T090000Z", "DTSTART:20261116T100000Z",
		"END:VEVENT",
		"BEGIN:VEVENT", "UID:s@example.org", "RECURRENCE-ID:20261123T090000Z", "DTSTART:20261123T110000Z",
		"END:VEVENT",
		"END:VCALENDAR"))
	events := named(calendar, "VEVENT")
	if len(events) != 3 {
		t.Fatalf("%d events", len(events))
	}
	for _, e := range events {
		if uid, _ := e.First("UID"); uid.Value != "s@example.org" {
			t.Errorf("uid %q", uid.Value)
		}
	}
	if _, ok := events[0].First("RECURRENCE-ID"); ok {
		t.Error("the master has a RECURRENCE-ID")
	}
	if id, _ := events[2].First("RECURRENCE-ID"); id.Value != "20261123T090000Z" {
		t.Errorf("recurrence id %q", id.Value)
	}
}

func TestAQuotedParameterWithAColonIsOneValue(t *testing.T) {
	calendar := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT",
		"ATTENDEE;CN=\"Lind: Bo\";PARTSTAT=ACCEPTED:mailto:bo@example.org", "END:VEVENT", "END:VCALENDAR"))
	attendee, ok := calendar.Components[0].First("ATTENDEE")
	if !ok || attendee.Param("CN") != "Lind: Bo" || attendee.Param("PARTSTAT") != "ACCEPTED" || attendee.Value != "mailto:bo@example.org" {
		t.Fatalf("got %+v", attendee)
	}
}

func TestUnfoldsAndAcceptsABareLF(t *testing.T) {
	calendar := mustRead(t, []byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nSUMMARY:Hello\n  wor\n\tld\nEND:VEVENT\nEND:VCALENDAR\n"))
	if s, _ := calendar.Components[0].First("SUMMARY"); s.Text() != "Hello world" {
		t.Errorf("summary %q", s.Text())
	}
}

func without(props []Property, name string) []Property {
	return slices.DeleteFunc(slices.Clone(props), func(p Property) bool { return p.Name == name })
}

func equalProps(a, b []Property) bool { return slices.EqualFunc(a, b, Property.Equal) }

func TestAnEditKeepsEverythingElse(t *testing.T) {
	calendar := mustRead(t, ics(
		"BEGIN:VCALENDAR", "VERSION:2.0",
		"BEGIN:VEVENT", "UID:e@example.org", "SUMMARY:Old", "X-MS-OLK-APPTSEQTIME:20261101T080000Z",
		"ATTACH;FMTTYPE=text/plain:https://example.org/a.txt", "CATEGORIES:Work,Home",
		"BEGIN:VALARM", "TRIGGER:-PT15M", "ACTION:DISPLAY", "END:VALARM",
		"BEGIN:VALARM", "TRIGGER:-P1D", "ACTION:AUDIO", "END:VALARM",
		"DESCRIPTION:Last", "END:VEVENT", "END:VCALENDAR"))
	event := calendar.Components[0]
	edited := event.Replacing("SUMMARY", NewProperty("SUMMARY", "New"))
	var before, after []string
	for _, p := range event.Properties {
		before = append(before, p.Name)
	}
	for _, p := range edited.Properties {
		after = append(after, p.Name)
	}
	if !slices.Equal(before, after) {
		t.Errorf("names %v", after)
	}
	changed := calendar
	changed.Components = []Component{edited}
	back := mustRead(t, Write(changed))
	result := back.Components[0]
	if s, _ := result.First("SUMMARY"); s.Text() != "New" {
		t.Errorf("summary %q", s.Text())
	}
	if !equalProps(without(result.Properties, "SUMMARY"), without(event.Properties, "SUMMARY")) {
		t.Error("the other properties changed")
	}
	if !slices.EqualFunc(result.Components, event.Components, Component.Equal) || !equalProps(back.Properties, calendar.Properties) {
		t.Error("the rest changed")
	}
}

func TestReplacingKeepsThePlaceOfTheFirstAndDropsTheOthers(t *testing.T) {
	event := Component{Name: "VEVENT", Properties: []Property{
		NewProperty("A", "1"), NewProperty("X", "a"), NewProperty("B", "2"), NewProperty("X", "b"),
	}}
	out := event.Replacing("X", NewProperty("X", "z"))
	var values []string
	for _, p := range out.Properties {
		values = append(values, p.Value)
	}
	if !slices.Equal(values, []string{"1", "z", "2"}) {
		t.Errorf("values %v", values)
	}
	if added := event.Replacing("Y", NewProperty("Y", "y")); added.Properties[len(added.Properties)-1].Name != "Y" {
		t.Error("a new property is not last")
	}
	var left []string
	for _, p := range event.Replacing("X").Properties {
		left = append(left, p.Name)
	}
	if !slices.Equal(left, []string{"A", "B"}) {
		t.Errorf("left %v", left)
	}
}

func TestWritingFoldsAt75OctetsWithCRLF(t *testing.T) {
	long := strings.Repeat("ö", 100)
	calendar := Component{Name: "VCALENDAR", Components: []Component{{Name: "VEVENT", Properties: []Property{NewProperty("SUMMARY", long)}}}}
	data := Write(calendar)
	lines := bytes.Split(data, []byte("\n"))
	lines = lines[:len(lines)-1]
	for _, l := range lines {
		if !bytes.HasSuffix(l, []byte("\r")) || len(l)-1 > 75 {
			t.Errorf("line %q", l)
		}
	}
	if len(lines) <= 4 {
		t.Errorf("%d lines", len(lines))
	}
	if s, _ := mustRead(t, data).Components[0].First("SUMMARY"); s.Value != long {
		t.Errorf("summary %q", s.Value)
	}
}

func TestUnbalancedBeginAndEndAreMalformed(t *testing.T) {
	for _, lines := range [][]string{
		{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "END:VCALENDAR"},
		{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "END:VEVENT"},
		{"BEGIN:VCALENDAR", "END:VCALENDAR", "END:VCALENDAR"},
		{"BEGIN:VEVENT", "END:VEVENT"},
		{"SUMMARY:x"},
		{},
	} {
		if _, err := Read(ics(lines...)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%v: %v", lines, err)
		}
	}
}

func repeated(n int, lines ...string) []string {
	var out []string
	for range n {
		out = append(out, lines...)
	}
	return out
}

func calendarOf(inner ...string) []byte {
	return ics(append(append([]string{"BEGIN:VCALENDAR"}, inner...), "END:VCALENDAR")...)
}

func TestAComponentFloodIsTooLarge(t *testing.T) {
	if _, err := Read(calendarOf(repeated(1_001, "BEGIN:VEVENT", "END:VEVENT")...)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestDeepNestingIsTooLarge(t *testing.T) {
	if _, err := Read(ics(repeated(20, "BEGIN:VCALENDAR")...)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestAnOversizedResourceIsTooLarge(t *testing.T) {
	if _, err := Read(make([]byte, MaxBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestAnAlarmFloodIsTooLarge(t *testing.T) {
	inner := append(append([]string{"BEGIN:VEVENT"}, repeated(11, "BEGIN:VALARM", "END:VALARM")...), "END:VEVENT")
	if _, err := Read(calendarOf(inner...)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestALatin1ValueFallsBack(t *testing.T) {
	data := append([]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:M"), 0xF6)
	data = append(data, []byte("te\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")...)
	if s, _ := mustRead(t, data).Components[0].First("SUMMARY"); s.Text() != "Möte" {
		t.Errorf("summary %q", s.Text())
	}
}

func TestALargeInlineAttachmentSurvives(t *testing.T) {
	blob := strings.Repeat("QUJD", 256*1024)
	data := calendarOf("BEGIN:VEVENT", "UID:big@example.org", "ATTACH;VALUE=BINARY;ENCODING=BASE64:"+blob, "END:VEVENT")
	if len(data) >= MaxBytes {
		t.Fatalf("%d bytes", len(data))
	}
	calendar := mustRead(t, data)
	if a, _ := calendar.Components[0].First("ATTACH"); a.Value != blob {
		t.Error("the attachment changed")
	}
	if back := mustRead(t, Write(calendar)); !back.Equal(calendar) {
		t.Error("the round trip changed it")
	}
}

func TestATextPropertyEscapesAndRoundTrips(t *testing.T) {
	text := "a, b; c \\ d\ne"
	calendar := Component{Name: "VCALENDAR", Components: []Component{{Name: "VEVENT", Properties: []Property{TextProperty("SUMMARY", text)}}}}
	if s, _ := mustRead(t, Write(calendar)).Components[0].First("SUMMARY"); s.Text() != text {
		t.Errorf("summary %q", s.Text())
	}
}

func TestAGroupSurvivesARoundTrip(t *testing.T) {
	calendar := mustRead(t, calendarOf("BEGIN:VEVENT", "item1.X-FOO:x", "END:VEVENT"))
	if p, _ := calendar.Components[0].First("X-FOO"); p.Group != "item1" {
		t.Errorf("group %q", p.Group)
	}
	if back := mustRead(t, Write(calendar)); !back.Equal(calendar) {
		t.Error("the round trip changed it")
	}
}

func TestABareParameterIsNotATypeInCalendars(t *testing.T) {
	calendar := mustRead(t, calendarOf("BEGIN:VEVENT", "DTSTART;FOO:20261109", "END:VEVENT"))
	p, _ := calendar.Components[0].First("DTSTART")
	if len(p.Params) != 1 || p.Params[0].Name != "FOO" || len(p.Params[0].Values) != 0 {
		t.Errorf("params %+v", p.Params)
	}
	written := Write(calendar)
	if !bytes.Contains(written, []byte("DTSTART;FOO:20261109\r\n")) {
		t.Errorf("written %q", written)
	}
	if back := mustRead(t, written); !back.Equal(calendar) {
		t.Error("the round trip changed it")
	}
}

func TestALoneCRInAValueIsStrippedConsistently(t *testing.T) {
	calendar := mustRead(t, []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nX-A:one\rtwo\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	written := Write(calendar)
	if bytes.Contains(bytes.ReplaceAll(written, []byte("\r\n"), nil), []byte("\r")) {
		t.Errorf("written %q", written)
	}
	once := mustRead(t, written)
	if p, _ := once.Components[0].First("X-A"); p.Value != "onetwo" {
		t.Errorf("value %q", p.Value)
	}
	if !bytes.Equal(Write(once), written) {
		t.Error("writing again changed it")
	}
}

func nested(levels int) []byte {
	return calendarOf(append(repeated(levels, "BEGIN:X-N"), repeated(levels, "END:X-N")...)...)
}

func TestTheComponentCapBoundary(t *testing.T) {
	if c := mustRead(t, calendarOf(repeated(999, "BEGIN:VEVENT", "END:VEVENT")...)); len(c.Components) != 999 {
		t.Errorf("%d components", len(c.Components))
	}
	if _, err := Read(calendarOf(repeated(1_000, "BEGIN:VEVENT", "END:VEVENT")...)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestTheAlarmCapBoundary(t *testing.T) {
	alarms := func(n int) []byte {
		return calendarOf(append(append([]string{"BEGIN:VEVENT"}, repeated(n, "BEGIN:VALARM", "END:VALARM")...), "END:VEVENT")...)
	}
	if c := mustRead(t, alarms(10)); len(c.Components[0].Components) != 10 {
		t.Errorf("%d alarms", len(c.Components[0].Components))
	}
	if _, err := Read(alarms(11)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestThePropertyCapBoundary(t *testing.T) {
	props := func(n int) []byte {
		inner := []string{"BEGIN:VEVENT"}
		for i := range n {
			inner = append(inner, fmt.Sprintf("X-P%d:v", i))
		}
		return calendarOf(append(inner, "END:VEVENT")...)
	}
	if c := mustRead(t, props(2_000)); len(c.Components[0].Properties) != 2_000 {
		t.Errorf("%d properties", len(c.Components[0].Properties))
	}
	if _, err := Read(props(2_001)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestTheDepthCapBoundary(t *testing.T) {
	if _, err := Read(nested(MaxDepth - 1)); err != nil {
		t.Errorf("one under the cap: %v", err)
	}
	if _, err := Read(nested(MaxDepth)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("at the cap: %v", err)
	}
}

// TestAnUnknownPropertyIsWrittenBackAsRead: properties the app does not know (X-…, COLOR, an
// ATTACH with parameters, quoting the writer would not use) come back byte for byte in their
// content line after an edit elsewhere in the event.
func TestAnUnknownPropertyIsWrittenBackAsRead(t *testing.T) {
	unknown := []string{
		"X-WR-OWN;X-PARAM=\"quoted\";Y=a,\"b\":Some\\, value",
		"COLOR:turquoise",
		"ATTACH;FMTTYPE=\"text/plain\";X-LABEL=\"a.txt\":https://example.org/a.txt",
		"ATTENDEE;CN=\"Bo\";X-NUM-GUESTS=0:mailto:bo@example.org",
		"x-lower;x-p=v:keeps its case",
		"X-CARET;X-P=\"a^nb\":v",
	}
	inner := append([]string{"BEGIN:VEVENT", "UID:u@example.org", "SUMMARY:Old"}, unknown...)
	calendar := mustRead(t, calendarOf(append(inner, "END:VEVENT")...))
	changed := calendar
	changed.Components = []Component{calendar.Components[0].Replacing("SUMMARY", TextProperty("SUMMARY", "New"))}
	written := string(bytes.ReplaceAll(Write(changed), []byte("\r\n "), nil))
	for _, line := range unknown {
		if !strings.Contains(written, "\r\n"+line+"\r\n") {
			t.Errorf("%q was not written back as read:\n%s", line, written)
		}
	}
	if !strings.Contains(written, "\r\nSUMMARY:New\r\n") {
		t.Error("the edit is missing")
	}
	// A property changed after reading is written from its fields.
	p, _ := calendar.Components[0].First("ATTENDEE")
	p.Params = []Parameter{{Name: "CN", Values: []string{"Bo Lind"}}}
	again := string(Write(Component{Name: "VCALENDAR", Components: []Component{{Name: "VEVENT", Properties: []Property{p}}}}))
	if !strings.Contains(again, "\r\nATTENDEE;CN=Bo Lind:mailto:bo@example.org\r\n") {
		t.Errorf("the changed property:\n%s", again)
	}
}

// TestReadWriteReadIsTheSame: what Read takes, Write then Read gives the same, but for what the
// writer cleans (a CR in a value, a parameter name with characters no name has).
func TestReadWriteReadIsTheSame(t *testing.T) {
	for _, data := range readFixtures() {
		first, err := Read(data)
		if err != nil {
			continue
		}
		written := Write(first)
		second, err := Read(written)
		if err != nil {
			t.Errorf("%q wrote %q, which does not read: %v", data, written, err)
			continue
		}
		if !second.Equal(normalized(first)) {
			t.Errorf("%q read back differently", data)
		}
		if !bytes.Equal(Write(second), written) {
			t.Errorf("%q wrote differently the second time", data)
		}
	}
}
