// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	me          = "me@example.org"
	organizerAt = "org@example.org"
)

var replyNow = time.Unix(1_793_000_000, 0)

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

func without(props []Property, name string) []Property {
	return slices.DeleteFunc(slices.Clone(props), func(p Property) bool { return p.Name == name })
}

func equalProps(a, b []Property) bool { return slices.EqualFunc(a, b, Property.Equal) }

// fixture is testdata/itip/<name>.ics with its ${…} fields filled from vars over defaults, a
// field left empty taking its line away, and CRLF line ends.
func fixture(t testing.TB, name string, vars map[string]string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "itip", name+".ics"))
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{
		"METHOD": "REQUEST", "SEQUENCE": "0", "START": "20261109T090000", "END": "20261109T100000",
		"LOCATION": "Room 1", "STAMP": "20261101T120000Z", "OWN_PARTSTAT": "NEEDS-ACTION",
		"ATTENDEE": "bo@example.org", "PARTSTAT": "ACCEPTED",
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		line = os.Expand(line, func(key string) string {
			if v, ok := vars[key]; ok {
				return v
			}
			return defaults[key]
		})
		if line != "" {
			lines = append(lines, line)
		}
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

func outlook(t testing.TB, vars map[string]string) []byte { return fixture(t, "outlook", vars) }

func google(t testing.TB, method string) []byte {
	return fixture(t, "google", map[string]string{"METHOD": method})
}

func stalwart(t testing.TB) []byte { return fixture(t, "stalwart", nil) }

func replyFrom(t testing.TB, attendee string, extra bool) []byte {
	vars := map[string]string{"ATTENDEE": attendee}
	if extra {
		vars["EXTRA_ATTENDEE"] = "ATTENDEE;PARTSTAT=DECLINED:mailto:other@example.org"
	}
	return fixture(t, "reply", vars)
}

func googleCancel(t testing.TB, recurrenceID string) []byte {
	vars := map[string]string{}
	if recurrenceID != "" {
		vars["RECURRENCE_ID"] = "RECURRENCE-ID:" + recurrenceID
	}
	return fixture(t, "google-cancel", vars)
}

func mustITIP(t *testing.T, data []byte, method string) ITIPMessage {
	t.Helper()
	m, ok := ReadITIP(data, method)
	if !ok {
		t.Fatalf("%q did not read", data)
	}
	return m
}

func vevents(c Component) []Component { return named(c, "VEVENT") }

func ownLine(event Component) (Property, bool) {
	for _, a := range event.All("ATTENDEE") {
		if strings.ToLower(a.Value) == "mailto:"+me {
			return a, true
		}
	}
	return Property{}, false
}

func ownPartstat(event Component) string {
	p, _ := ownLine(event)
	return p.Param("PARTSTAT")
}

// storedCopy is a stored copy: the invitation applied to nothing.
func storedCopy(t *testing.T, data []byte) Component {
	t.Helper()
	return Applying(mustITIP(t, data, ""), nil, Own{me})
}

func value(c Component, name string) string {
	p, _ := c.First(name)
	return p.Value
}

func has(c Component, name string) bool {
	_, ok := c.First(name)
	return ok
}

func findEvent(all []Component, recurrenceID string) (Component, bool) {
	for _, e := range all {
		if value(e, "RECURRENCE-ID") == recurrenceID && has(e, "RECURRENCE-ID") == (recurrenceID != "") {
			return e, true
		}
	}
	return Component{}, false
}

func ptrTo[T any](v T) *T { return &v }

func mustSplit(t *testing.T, data []byte) FeedSplit {
	t.Helper()
	split, err := ReadFeed(data)
	if err != nil {
		t.Fatalf("splitting: %v", err)
	}
	return split
}

func object(t *testing.T, split FeedSplit, href string) Component {
	t.Helper()
	i := slices.IndexFunc(split.Objects, func(o FeedObject) bool { return o.Href == href })
	if i < 0 {
		t.Fatalf("no %s", href)
	}
	return mustRead(t, split.Objects[i].Data)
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

func nested(levels int) []byte {
	return calendarOf(append(repeated(levels, "BEGIN:X-N"), repeated(levels, "END:X-N")...)...)
}

// hostileFeed is a published calendar of about limits.MaxFeedBytes bytes: lines with perLine bare
// parameters (X;A;A;…:v), as many as the read's entries allow when fitting, else to fill the size;
// the rest long text lines.
func hostileFeed(limits Limits, perLine int, fitting bool) []byte {
	size := limits.MaxFeedBytes - 1024
	line := "X" + strings.Repeat(";A", perLine) + ":v\r\n"
	lines := size / len(line)
	if fitting {
		lines = min(lines, (size/EntryBytes)/(perLine+1)*9/10)
	}
	pad := "DESCRIPTION:" + strings.Repeat("x", 2_000) + "\r\n"
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n")
	properties := 0
	add := func(text string) {
		if properties%limits.MaxProperties == 0 {
			if properties > 0 {
				b.WriteString("END:VEVENT\r\n")
			}
			b.WriteString("BEGIN:VEVENT\r\n")
		}
		b.WriteString(text)
		properties++
	}
	for range lines {
		add(line)
	}
	for b.Len()+len(pad)+64 < size {
		add(pad)
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return []byte(b.String())
}

// retained is the heap a read keeps alive.
func retained(read func() any) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	kept := read()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(kept)
	if after.HeapAlloc < before.HeapAlloc {
		return 0
	}
	return after.HeapAlloc - before.HeapAlloc
}

func readICS(t *testing.T, lines ...string) Component {
	t.Helper()
	c, err := Read([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// step runs one step of a scenario and ends the scenario when it fails: the steps after it build
// on the state it leaves.
func step(t *testing.T, name string, body func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, body) {
		t.FailNow()
	}
}

func readWith(t *testing.T, limits Limits, data []byte) (Component, error) {
	t.Helper()
	return ReadWith(data, limits)
}
