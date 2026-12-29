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

// sampleCalendar is the one calendar the scenario reads, edits and writes: a time zone, an event
// with an alarm and properties nothing here knows, a weekly series with an override, and an event
// of the odd shapes a server may send (a group, a bare parameter, a value with a non-ASCII text).
var sampleCalendar = ics(
	"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
	"BEGIN:VTIMEZONE", "TZID:Europe/Stockholm",
	"BEGIN:STANDARD", "DTSTART:19701025T030000", "TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "END:STANDARD",
	"BEGIN:DAYLIGHT", "DTSTART:19700329T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200", "END:DAYLIGHT",
	"END:VTIMEZONE",
	"BEGIN:VEVENT", "UID:a1@example.org", "DTSTART;TZID=Europe/Stockholm:20261109T090000",
	"SUMMARY:Möte\\, med Bo", "LOCATION:"+strings.Repeat("ö", 100),
	"ATTENDEE;CN=\"Lind: Bo\";PARTSTAT=ACCEPTED;X-NUM-GUESTS=0:mailto:bo@example.org",
	"X-WR-OWN;X-PARAM=\"quoted\";Y=a,\"b\":Some\\, value",
	"COLOR:turquoise",
	"ATTACH;FMTTYPE=\"text/plain\";X-LABEL=\"a.txt\":https://example.org/a.txt",
	"x-lower;x-p=v:keeps its case",
	"X-CARET;X-P=\"a^nb\":v",
	"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM",
	"BEGIN:VALARM", "ACTION:AUDIO", "TRIGGER:-P1D", "END:VALARM",
	"END:VEVENT",
	"BEGIN:VEVENT", "UID:s@example.org", "DTSTART:20261109T090000Z", "RRULE:FREQ=WEEKLY", "SUMMARY:Weekly", "END:VEVENT",
	"BEGIN:VEVENT", "UID:s@example.org", "RECURRENCE-ID:20261116T090000Z", "DTSTART:20261116T100000Z", "END:VEVENT",
	"BEGIN:VEVENT", "UID:odd@example.org", "item1.X-FOO:x", "DTSTART;FOO:20261109", "END:VEVENT",
	"END:VCALENDAR")

// The calendar reader and writer: one sample calendar read, written, edited and written again,
// then the hostile shapes the caps refuse, each cap set small (Limits) and crossed with a few items.
func TestICalReadAndWrite(t *testing.T) {
	calendar := mustRead(t, sampleCalendar)
	events := named(calendar, "VEVENT")
	if len(events) != 4 {
		t.Fatalf("%d events in the sample", len(events))
	}
	meeting, series, override, odd := events[0], events[1], events[2], events[3]

	step(t, "an event with an alarm and a time zone is read whole", func(t *testing.T) {
		if calendar.Name != "VCALENDAR" {
			t.Fatalf("%q", calendar.Name)
		}
		if s, _ := meeting.First("SUMMARY"); s.Text() != "Möte, med Bo" {
			t.Errorf("summary %q", s.Text())
		}
		if d, _ := meeting.First("DTSTART"); d.Param("TZID") != "Europe/Stockholm" {
			t.Errorf("tzid %q", d.Param("TZID"))
		}
		if len(named(meeting, "VALARM")) != 2 {
			t.Error("an alarm is missing")
		}
		if zones := named(calendar, "VTIMEZONE"); len(zones) != 1 || !slices.Equal(names(zones[0].Components), []string{"STANDARD", "DAYLIGHT"}) {
			t.Errorf("zones %+v", zones)
		}
	})

	step(t, "a series keeps its override, and a quoted parameter with a colon is one value", func(t *testing.T) {
		if has(series, "RECURRENCE-ID") || value(override, "RECURRENCE-ID") != "20261116T090000Z" || value(series, "UID") != value(override, "UID") {
			t.Fatalf("series %+v override %+v", series, override)
		}
		attendee, _ := meeting.First("ATTENDEE")
		if attendee.Param("CN") != "Lind: Bo" || attendee.Param("PARTSTAT") != "ACCEPTED" || attendee.Value != "mailto:bo@example.org" {
			t.Errorf("attendee %+v", attendee)
		}
	})

	step(t, "a group, a bare parameter and a Latin-1 or lone-CR value are read as sent", func(t *testing.T) {
		if p, _ := odd.First("X-FOO"); p.Group != "item1" {
			t.Errorf("group %q", p.Group)
		}
		p, _ := odd.First("DTSTART")
		if len(p.Params) != 1 || p.Params[0].Name != "FOO" || len(p.Params[0].Values) != 0 {
			t.Errorf("a bare parameter %+v", p.Params)
		}
		latin := bytes.Replace(sampleCalendar, []byte("Möte"), append([]byte("M"), append([]byte{0xF6}, []byte("te")...)...), 1)
		if s, _ := mustRead(t, latin).Components[1].First("SUMMARY"); s.Text() != "Möte, med Bo" {
			t.Errorf("latin-1 %q", s.Text())
		}
		cr := bytes.Replace(sampleCalendar, []byte("SUMMARY:Weekly"), []byte("SUMMARY:Week\rly"), 1)
		out := Write(mustRead(t, cr))
		if bytes.Contains(bytes.ReplaceAll(out, []byte("\r\n"), nil), []byte("\r")) || value(named(mustRead(t, out), "VEVENT")[1], "SUMMARY") != "Weekly" {
			t.Errorf("a lone CR is written out: %q", out)
		}
	})

	step(t, "continuation lines unfold and a bare LF ends a line", func(t *testing.T) {
		unix := bytes.ReplaceAll(sampleCalendar, []byte("\r\n"), []byte("\n"))
		unix = bytes.Replace(unix, []byte("SUMMARY:Weekly"), []byte("SUMMARY:Week\n\tly"), 1)
		if !mustRead(t, unix).Equal(calendar) {
			t.Error("the same calendar with LF line ends and a folded line reads differently")
		}
	})

	var written []byte
	step(t, "writing folds at 75 octets with CRLF and reads back the same", func(t *testing.T) {
		written = Write(calendar)
		lines := bytes.Split(written, []byte("\n"))
		lines = lines[:len(lines)-1]
		folded := false
		for _, l := range lines {
			if !bytes.HasSuffix(l, []byte("\r")) || len(l)-1 > 75 {
				t.Errorf("line %q", l)
			}
			folded = folded || bytes.HasPrefix(l, []byte(" "))
		}
		if !folded {
			t.Error("the 100-character location was not folded")
		}
		again := mustRead(t, written)
		if !again.Equal(calendar) || !bytes.Equal(Write(again), written) {
			t.Error("write then read is not stable")
		}
	})

	var edited Component
	step(t, "an edit keeps everything else, unknown properties as read, and the summary's place", func(t *testing.T) {
		changed := meeting.Replacing("SUMMARY", TextProperty("SUMMARY", "New, text"))
		edited = calendar
		edited.Components = slices.Clone(calendar.Components)
		edited.Components[slices.IndexFunc(edited.Components, func(c Component) bool { return value(c, "UID") == "a1@example.org" })] = changed
		back := named(mustRead(t, Write(edited)), "VEVENT")[0]
		if s, _ := back.First("SUMMARY"); s.Text() != "New, text" || !equalProps(without(back.Properties, "SUMMARY"), without(meeting.Properties, "SUMMARY")) ||
			!slices.EqualFunc(back.Components, meeting.Components, Component.Equal) {
			t.Error("the edit changed more than the summary")
		}
		before := slices.IndexFunc(meeting.Properties, func(p Property) bool { return p.Name == "SUMMARY" })
		if i := slices.IndexFunc(back.Properties, func(p Property) bool { return p.Name == "SUMMARY" }); i != before {
			t.Errorf("the summary moved from place %d to %d", before, i)
		}
		text := string(bytes.ReplaceAll(Write(edited), []byte("\r\n "), nil))
		for _, line := range []string{
			"X-WR-OWN;X-PARAM=\"quoted\";Y=a,\"b\":Some\\, value", "COLOR:turquoise",
			"ATTACH;FMTTYPE=\"text/plain\";X-LABEL=\"a.txt\":https://example.org/a.txt",
			"ATTENDEE;CN=\"Lind: Bo\";PARTSTAT=ACCEPTED;X-NUM-GUESTS=0:mailto:bo@example.org",
			"x-lower;x-p=v:keeps its case", "X-CARET;X-P=\"a^nb\":v", "DTSTART;FOO:20261109",
		} {
			if !strings.Contains(text, "\r\n"+line+"\r\n") {
				t.Errorf("%q was not written back as read", line)
			}
		}
	})

	step(t, "a property changed in the edit is written from its fields", func(t *testing.T) {
		p, _ := edited.Components[1].First("ATTENDEE")
		p.Params = []Parameter{{Name: "CN", Values: []string{"Bo Lind"}}}
		edited.Components[1] = edited.Components[1].Replacing("ATTENDEE", p)
		back := mustRead(t, Write(edited))
		if !strings.Contains(string(Write(edited)), "\r\nATTENDEE;CN=Bo Lind:mailto:bo@example.org\r\n") {
			t.Errorf("a changed property is written from its fields: %q", Write(edited))
		}
		if !back.Equal(edited) {
			t.Error("the edited calendar does not read back the same")
		}
	})

	step(t, "replacing keeps the place of the first and drops the others", func(t *testing.T) {
		repeatedProps := Component{Name: "VEVENT", Properties: []Property{NewProperty("A", "1"), NewProperty("X", "a"), NewProperty("B", "2"), NewProperty("X", "b")}}
		var values []string
		for _, p := range repeatedProps.Replacing("X", NewProperty("X", "z")).Properties {
			values = append(values, p.Value)
		}
		if !slices.Equal(values, []string{"1", "z", "2"}) {
			t.Errorf("replaced %v", values)
		}
		if added := repeatedProps.Replacing("Y", NewProperty("Y", "y")); added.Properties[len(added.Properties)-1].Name != "Y" {
			t.Error("a new property is not last")
		}
		if left := repeatedProps.Replacing("X"); len(left.Properties) != 2 {
			t.Errorf("removed leaves %d", len(left.Properties))
		}
	})

	step(t, "text with separators and a backslash round trips through the writer", func(t *testing.T) {
		text := "a, b; c \\ d\ne"
		back := mustRead(t, Write(Component{Name: "VCALENDAR", Components: []Component{{Name: "VEVENT", Properties: []Property{TextProperty("SUMMARY", text)}}}}))
		if s, _ := back.Components[0].First("SUMMARY"); s.Text() != text {
			t.Errorf("summary %q", s.Text())
		}
	})

	step(t, "unbalanced BEGIN and END are malformed", func(t *testing.T) {
		text := string(sampleCalendar)
		cut := func(s string) []byte { return []byte(strings.Replace(text, s, "", 1)) }
		for name, data := range map[string][]byte{
			"a missing END:VCALENDAR": cut("END:VCALENDAR\r\n"),
			"a missing END:VEVENT":    cut("END:VEVENT\r\n"),
			"an extra END":            []byte(text + "END:VCALENDAR\r\n"),
			"no calendar":             ics("BEGIN:VEVENT", "END:VEVENT"),
			"a bare property":         ics("SUMMARY:x"),
			"nothing":                 nil,
		} {
			if _, err := Read(data); !errors.Is(err, ErrMalformed) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	step(t, "a limit left zero is its default, the others as set", func(t *testing.T) {
		for name, limits := range map[string]Limits{"none set": {}, "only alarms": {MaxAlarms: 2}, "only depth": {MaxDepth: 4}} {
			if c, err := ReadWith(sampleCalendar, limits); err != nil || !c.Equal(calendar) {
				t.Errorf("%s: the sample is read differently or refused: %v", name, err)
			}
			if c, err := ReadPublishedWith(sampleCalendar, limits); err != nil || !c.Equal(calendar) {
				t.Errorf("%s published: the sample is read differently or refused: %v", name, err)
			}
			if split, err := ReadFeedWith(sampleCalendar, limits); err != nil || len(split.Objects) != 3 {
				t.Errorf("%s feed: %d objects, %v", name, len(split.Objects), err)
			}
		}
		if _, err := ReadWith(nested(5), Limits{MaxDepth: 4}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("the one limit set still holds: %v", err)
		}
		if _, err := ReadWith(nested(MaxDepth+1), Limits{MaxAlarms: 2}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a zero depth is the default depth: %v", err)
		}
	})

	step(t, "each cap is crossed by one item: components, depth, properties, alarms, bytes", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxComponents, limits.MaxDepth, limits.MaxProperties, limits.MaxAlarms, limits.MaxBytes = 5, 4, 3, 2, 2<<10
		manyEvents := func(n int) []byte { return calendarOf(repeated(n, "BEGIN:VEVENT", "END:VEVENT")...) }
		if c, err := readWith(t, limits, manyEvents(4)); err != nil || len(c.Components) != 4 {
			t.Errorf("4 events and the calendar are 5 components, the cap: %d, %v", len(c.Components), err)
		}
		if _, err := readWith(t, limits, manyEvents(5)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a component flood: %v", err)
		}
		if _, err := readWith(t, limits, nested(3)); err != nil {
			t.Errorf("one under the depth cap: %v", err)
		}
		if _, err := readWith(t, limits, nested(4)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("at the depth cap: %v", err)
		}
		props := func(n int) []byte {
			inner := []string{"BEGIN:VEVENT"}
			for i := range n {
				inner = append(inner, fmt.Sprintf("X-P%d:v", i))
			}
			return calendarOf(append(inner, "END:VEVENT")...)
		}
		if c, err := readWith(t, limits, props(3)); err != nil || len(c.Components[0].Properties) != 3 {
			t.Errorf("3 properties: %v", err)
		}
		if _, err := readWith(t, limits, props(4)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("4 properties: %v", err)
		}
		alarms := func(n int) []byte {
			return calendarOf(append(append([]string{"BEGIN:VEVENT"}, repeated(n, "BEGIN:VALARM", "END:VALARM")...), "END:VEVENT")...)
		}
		if c, err := readWith(t, limits, alarms(2)); err != nil || len(c.Components[0].Components) != 2 {
			t.Errorf("2 alarms: %v", err)
		}
		if _, err := readWith(t, limits, alarms(3)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("3 alarms: %v", err)
		}
		if _, err := readWith(t, limits, make([]byte, limits.MaxBytes+1)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past the byte cap: %v", err)
		}
		blob := strings.Repeat("QUJD", 300)
		big := calendarOf("BEGIN:VEVENT", "UID:big@example.org", "ATTACH;VALUE=BINARY;ENCODING=BASE64:"+blob, "END:VEVENT")
		c, err := readWith(t, limits, big)
		if err != nil {
			t.Fatalf("a large inline attachment under the cap: %v", err)
		}
		if a, _ := c.Components[0].First("ATTACH"); a.Value != blob || !mustRead(t, Write(c)).Equal(c) {
			t.Error("the attachment changed")
		}
	})

	step(t, "a line of too many parameter values is left out, one at the cap is kept", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxLineParameters = 8
		for _, extra := range []int{0, 1} {
			line := "X;A=" + strings.Repeat(",", limits.MaxLineParameters-1+extra) + ":v"
			c, err := readWith(t, limits, ics("BEGIN:VCALENDAR", line, "END:VCALENDAR"))
			if err != nil {
				t.Fatal(err)
			}
			if kept := len(c.All("X")); kept != 1-extra {
				t.Errorf("%d over the cap: %d kept", extra, kept)
			}
		}
	})

	step(t, "retained bytes stay in proportion to the bytes read, however short the lines", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxFeedBytes, limits.MaxProperties, limits.MaxLineParameters = 256<<10, 200, 40
		for _, perLine := range []int{limits.MaxLineParameters, 10, 1, 0} {
			for _, fitting := range []bool{false, true} {
				data := hostileFeed(limits, perLine, fitting)
				var err error
				live := retained(func() any {
					c, e := ReadPublishedWith(data, limits)
					err = e
					return c
				})
				if err != nil && (fitting || !errors.Is(err, ErrTooLarge)) {
					t.Errorf("%d per line, fitting %v: %v", perLine, fitting, err)
				}
				if bound := uint64(6 * len(data)); live > bound {
					t.Errorf("%d per line, fitting %v: %d bytes kept for %d read", perLine, fitting, live, len(data))
				}
			}
		}
	})

	step(t, "what Read takes, Write then Read gives again", func(t *testing.T) {
		for _, data := range readFixtures() {
			first, err := Read(data)
			if err != nil {
				continue
			}
			out := Write(first)
			second, err := Read(out)
			if err != nil {
				t.Errorf("%q wrote %q, which does not read: %v", data, out, err)
				continue
			}
			if !second.Equal(normalized(first)) || !bytes.Equal(Write(second), out) {
				t.Errorf("%q does not round trip", data)
			}
		}
	})
}
