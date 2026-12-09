// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

// The tests of Tests/OutwrightDAVTests/ICalendarFuzzTests.swift and ICalendarFeedFuzzTests.swift,
// and the fuzz targets FuzzRead and FuzzReadFeed, which they seed.

func randomBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// mutated is a fixture cut short or with a few bytes changed.
func mutated(rng *rand.Rand, fixture []byte) []byte {
	b := bytes.Clone(fixture)
	if rng.IntN(3) == 0 {
		return b[:rng.IntN(len(b)+1)]
	}
	for range 1 + rng.IntN(8) {
		if len(b) > 0 {
			b[rng.IntN(len(b))] = byte(rng.IntN(256))
		}
	}
	return b
}

type treeStats struct{ components, depth, properties int }

func statsOf(c Component, depth int) treeStats {
	s := treeStats{components: 1, depth: depth, properties: len(c.Properties)}
	for _, child := range c.Components {
		inner := statsOf(child, depth+1)
		s.components += inner.components
		s.depth = max(s.depth, inner.depth)
		s.properties = max(s.properties, inner.properties)
	}
	return s
}

// checkRead holds what a read calendar always is, and that writing it reads back the same.
func checkRead(t *testing.T, data []byte) {
	calendar, err := Read(data)
	if err != nil {
		return
	}
	s := statsOf(calendar, 1)
	if s.components > MaxComponents || s.depth > MaxDepth || s.properties > MaxProperties {
		t.Errorf("past the caps: %+v", s)
	}
	written := Write(calendar)
	back, err := Read(written)
	if err != nil {
		t.Errorf("%q wrote %q, which does not read: %v", data, written, err)
		return
	}
	if !back.Equal(normalized(calendar)) {
		t.Errorf("%q read back differently", data)
	}
	if !bytes.Equal(Write(back), written) {
		t.Errorf("%q wrote differently the second time", data)
	}
}

func readFixtures() [][]byte {
	attendees := []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT"}
	for i := range 3_000 {
		attendees = append(attendees, fmt.Sprintf("ATTENDEE:mailto:p%d@example.org", i))
	}
	return [][]byte{
		ics("BEGIN:VCALENDAR", "VERSION:2.0", "BEGIN:VTIMEZONE", "TZID:Europe/Stockholm", "BEGIN:STANDARD",
			"DTSTART:19701025T030000", "END:STANDARD", "END:VTIMEZONE", "BEGIN:VEVENT", "UID:a@example.org",
			"DTSTART;TZID=Europe/Stockholm:20261109T090000", "SUMMARY:Möte\\, med Bo",
			"ATTENDEE;CN=\"Lind: Bo\":mailto:bo@example.org", "BEGIN:VALARM", "TRIGGER:-PT15M", "END:VALARM",
			"END:VEVENT", "END:VCALENDAR"),
		ics(append(attendees, "END:VEVENT", "END:VCALENDAR")...),
		ics(repeated(10_000, "BEGIN:VEVENT")...),
		ics(append([]string{"BEGIN:VCALENDAR"}, repeated(10_000, "BEGIN:VEVENT")...)...),
		[]byte("BEGIN:VCALENDAR\r\nX-A;P=\"x\";Q=a^^b^'c;R:one\rtwo\x00three\r\n item.X-B;=v:\\n\r\nEND:VCALENDAR\r\n"),
		[]byte("BEGIN:VCALENDAR\nX-A;CN=\"unterminated:v\nX-B;;;:v\nEND:VCALENDAR"),
	}
}

func TestTheReaderNeverFailsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 0))
	// Random bytes stop at the first line, so a few thousand cover what they can reach.
	for range 2_000 {
		checkRead(t, randomBytes(rng, rng.IntN(8193)))
	}
	for _, fixture := range readFixtures() {
		checkRead(t, fixture)
		rounds := 200
		if len(fixture) > 10_000 {
			rounds = 40
		}
		for range rounds {
			checkRead(t, mutated(rng, fixture))
		}
	}
	// A quoted parameter value on an attachment.
	checkRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "ATTACH;FMTTYPE=\"text/plain\":x", "END:VEVENT", "END:VCALENDAR"))
}

func randomText(rng *rand.Rand) string {
	alphabet := []rune("abcXYZ019 ,;:\\\"^=-_åö€😀\n\r\t.")
	var b strings.Builder
	for range rng.IntN(121) {
		b.WriteRune(alphabet[rng.IntN(len(alphabet))])
	}
	return b.String()
}

func randomComponent(rng *rand.Rand, depth int) Component {
	pick := func(list ...string) string { return list[rng.IntN(len(list))] }
	c := Component{Name: "VCALENDAR"}
	if depth > 1 {
		c.Name = pick("VEVENT", "VTODO", "VALARM", "STANDARD", "X-THING")
	}
	for range rng.IntN(7) {
		var params []Parameter
		for range rng.IntN(3) {
			var values []string
			for range 1 + rng.IntN(2) {
				values = append(values, randomText(rng))
			}
			params = append(params, Parameter{Name: pick("CN", "TZID", "X-P"), Values: values})
		}
		c.Properties = append(c.Properties, Property{Name: pick("SUMMARY", "DTSTART", "ATTENDEE", "X-A-B", "CATEGORIES"), Params: params, Value: randomText(rng)})
	}
	if depth < 4 {
		for range rng.IntN(4) {
			c.Components = append(c.Components, randomComponent(rng, depth+1))
		}
	}
	return c
}

// normalized is what the writer is expected to change: line breaks in values and parameters
// become LF, and in a value then the escape \n; a parameter name keeps its name characters, and
// one left without any goes. A property still as read is written as read, so it stays.
func normalized(c Component) Component {
	out := Component{Name: c.Name}
	for _, p := range c.Properties {
		if text, _ := serialize(p); p.stillAsRead(text) {
			out.Properties = append(out.Properties, p)
			continue
		}
		q := Property{Group: p.Group, Name: p.Name}
		q.Value = strings.ReplaceAll(strings.NewReplacer("\r", "", "\x00", "").Replace(p.Value), "\n", "\\n")
		for _, param := range p.Params {
			name := strings.ToUpper(Token(param.Name))
			if name == "" {
				continue
			}
			var values []string
			for _, v := range param.Values {
				values = append(values, Clean(v))
			}
			q.Params = append(q.Params, Parameter{Name: name, Values: values})
		}
		out.Properties = append(out.Properties, q)
	}
	for _, child := range c.Components {
		out.Components = append(out.Components, normalized(child))
	}
	return out
}

func TestWriteThenReadIsStable(t *testing.T) {
	rng := rand.New(rand.NewPCG(99, 0))
	for range 500 {
		tree := randomComponent(rng, 1)
		data := Write(tree)
		back, err := Read(data)
		if err != nil {
			t.Fatalf("%q: %v", data, err)
		}
		if !back.Equal(normalized(tree)) {
			t.Errorf("%q read back as %+v", data, back)
		}
		if !bytes.Equal(Write(back), data) {
			t.Errorf("%q wrote differently", data)
		}
	}
}

// checkFeed holds what a split feed always is: every object one CalDAV resource reads.
func checkFeed(t *testing.T, data []byte) {
	split, err := ReadFeed(data)
	if err != nil {
		return
	}
	if len(split.Objects) > MaxFeedObjects {
		t.Errorf("%d objects", len(split.Objects))
	}
	for _, o := range split.Objects {
		if _, err := Read(o.Data); err != nil {
			t.Errorf("%s does not read: %v", o.Href, err)
		}
	}
}

func TestTheFeedReaderNeverFailsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 0))
	for range 1_000 {
		checkFeed(t, randomBytes(rng, rng.IntN(4097)))
	}
	for range 400 {
		checkFeed(t, mutated(rng, fakes.WorkFeed()))
	}
	checkFeed(t, fakes.Feed([]string{fakes.FeedReview}, "Name"))
}
