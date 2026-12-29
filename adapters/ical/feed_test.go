// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/fakes"
)

// padded is a feed whose one zone is padded to padding bytes, with count events naming it.
func padded(padding, count int) []byte {
	zone := strings.Join([]string{"BEGIN:VTIMEZONE", "TZID:Z", "X-PAD:" + strings.Repeat("a", padding), "BEGIN:STANDARD",
		"DTSTART:16010101T030000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0100", "END:STANDARD", "END:VTIMEZONE"}, "\r\n")
	components := []string{zone}
	for i := range count {
		components = append(components, fakes.FeedEvent([]string{fmt.Sprintf("UID:p%d", i), "DTSTART;TZID=Z:20261110T100000", fmt.Sprintf("SUMMARY:p%d", i)}))
	}
	return fakes.Feed(components, "Work")
}

func splitWith(t *testing.T, limits Limits, data []byte) (FeedSplit, error) {
	t.Helper()
	return ReadFeedWith(data, limits)
}

// A published calendar (fakes.WorkFeed, shaped like the file Microsoft 365 publishes) cut into
// one calendar object per UID, and the caps on the cut set small.
func TestICalFeed(t *testing.T) {
	work := mustSplit(t, fakes.WorkFeed())

	step(t, "a split groups by UID, names only the zones used and drops alarms", func(t *testing.T) {
		var hrefs []string
		for _, o := range work.Objects {
			hrefs = append(hrefs, o.Href)
			if bytes.Contains(o.Data, []byte("BEGIN:VALARM")) {
				t.Errorf("%s has an alarm", o.Href)
			}
		}
		if !slices.Equal(hrefs, []string{"uid:d1", "uid:e1", "uid:s1"}) {
			t.Errorf("hrefs %v", hrefs)
		}
		series := object(t, work, "uid:s1")
		if len(named(series, "VEVENT")) != 2 || len(named(series, "VTIMEZONE")) != 1 {
			t.Errorf("series %v", names(series.Components))
		}
		if len(named(object(t, work, "uid:d1"), "VTIMEZONE")) != 0 || len(named(object(t, work, "uid:e1"), "VTIMEZONE")) != 1 {
			t.Error("a zone is named by an object that does not use it, or left from one that does")
		}
	})

	step(t, "an event without a UID is refused and the name is read", func(t *testing.T) {
		if len(work.Refused) != 1 || work.Name != "Work" {
			t.Errorf("%d refused, name %q", len(work.Refused), work.Name)
		}
		for _, o := range append(slices.Clone(work.Objects), work.Refused...) {
			if strings.Contains(o.Href, "t1") {
				t.Errorf("the task is %s", o.Href)
			}
		}
	})

	step(t, "an ETag is stable and changes only for the object that changed", func(t *testing.T) {
		again := mustSplit(t, fakes.WorkFeed())
		if !slices.EqualFunc(work.Objects, again.Objects, func(a, b FeedObject) bool {
			return a.Href == b.Href && a.ETag == b.ETag && bytes.Equal(a.Data, b.Data)
		}) {
			t.Error("the same file split differently")
		}
		renamed := strings.Replace(fakes.FeedReview, "SUMMARY:Review", "SUMMARY:Review 2", 1)
		changed := mustSplit(t, fakes.Feed([]string{fakes.FeedStandup, fakes.FeedStandupMoved, renamed, fakes.FeedConference}, "Work"))
		etags := map[string]string{}
		for _, o := range work.Objects {
			etags[o.Href] = o.ETag
		}
		for _, o := range changed.Objects {
			if (etags[o.Href] == o.ETag) != (o.Href != "uid:e1") {
				t.Errorf("%s etag", o.Href)
			}
		}
	})

	step(t, "the name is clamped", func(t *testing.T) {
		split := mustSplit(t, fakes.Feed([]string{fakes.FeedReview}, strings.Repeat("N", 300)))
		if n := utf8.RuneCountInString(split.Name); n != FeedNameLength {
			t.Errorf("name of %d", n)
		}
	})

	step(t, "the object cap counts events without a UID, and a feed reads past one resource's component cap", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxFeedObjects = 3
		if split, err := splitWith(t, limits, fakes.ManyFeed(3)); err != nil || len(split.Objects) != 3 {
			t.Errorf("3 objects: %d, %v", len(split.Objects), err)
		}
		if _, err := splitWith(t, limits, fakes.ManyFeed(4)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("4 objects: %v", err)
		}
		events := make([]string, 4)
		for i := range events {
			events[i] = fakes.FeedEvent([]string{"DTSTART:20261110T100000Z", fmt.Sprintf("SUMMARY:x%d", i)})
		}
		if _, err := splitWith(t, limits, fakes.Feed(events, "Work")); !errors.Is(err, ErrTooLarge) {
			t.Errorf("events without a UID: %v", err)
		}
		limits = DefaultLimits()
		limits.MaxComponents = 4
		if split, err := splitWith(t, limits, fakes.ManyFeed(9)); err != nil || len(split.Objects) != 9 {
			t.Errorf("a feed with more components than one resource holds: %d, %v", len(split.Objects), err)
		}
	})

	step(t, "an oversized zone is left out and the total output is capped", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxFeedZoneBytes = 512
		split, err := splitWith(t, limits, padded(limits.MaxFeedZoneBytes, 3))
		if err != nil || len(split.Objects) != 3 {
			t.Fatalf("%d objects, %v", len(split.Objects), err)
		}
		for _, o := range split.Objects {
			if bytes.Contains(o.Data, []byte("X-PAD")) {
				t.Errorf("%s has the zone", o.Href)
			}
		}
		limits.MaxFeedZoneBytes, limits.MaxFeedOutputBytes = 1<<10, 2<<10
		if _, err := splitWith(t, limits, padded(400, 4)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("each object carries a copy of the zone: %v", err)
		}
	})

	step(t, "an object past one resource's bytes is refused, the others kept", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxBytes = 700
		split, err := splitWith(t, limits, fakes.Feed([]string{fakes.FeedConference, fakes.FeedEvent([]string{"UID:big", "DTSTART:20261110T100000Z", "DESCRIPTION:" + strings.Repeat("x", 800)})}, "Work"))
		if err != nil || len(split.Objects) != 1 || len(split.Refused) != 1 || split.Refused[0].Href != "uid:big" || split.Refused[0].Data != nil {
			t.Errorf("%d objects, %d refused, %v", len(split.Objects), len(split.Refused), err)
		}
	})
}

// What reading and writing hostile content lines costs: the steps taken and the memory stay in
// proportion to the bytes, with the caps set small.
func TestICalCost(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxBytes, limits.MaxFeedBytes, limits.MaxLineParameters = 32<<10, 64<<10, 8

	// hostile is a calendar of lines of the given width of empty parameter values: X;A=,,,…:v.
	hostile := func(lines, width int) []byte {
		var b strings.Builder
		b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u@example.org\r\n")
		for range lines {
			b.WriteString("X;A=" + strings.Repeat(",", width) + ":v\r\n")
		}
		b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
		return []byte(b.String())
	}
	// onePass checks a read took about one pass over its input: each byte copied once as lines
	// unfold, each line parsed once as far as its cap.
	onePass := func(t *testing.T, counts map[string]int, data []byte, perLine int) {
		t.Helper()
		if unfold := counts["unfold"]; unfold == 0 || float64(unfold) > 1.5*float64(len(data)) {
			t.Errorf("unfolding %d bytes copied %d", len(data), unfold)
		}
		linear := 0
		for line := range strings.SplitSeq(string(data), "\r\n") {
			linear += min(len(line), len("X;A=")+perLine) + 1
		}
		if lines := counts["line"]; lines == 0 || float64(lines) > 1.5*float64(linear) {
			t.Errorf("parsing took %d steps, one pass is %d", lines, linear)
		}
	}
	counting := func(t *testing.T, f func()) map[string]int {
		t.Helper()
		counts := map[string]int{}
		countWork = func(loop string, n int) { counts[loop] += n }
		t.Cleanup(func() { countWork = nil })
		f()
		countWork = nil
		return counts
	}

	step(t, "a line of parameter values under the cap reads whole, in one pass", func(t *testing.T) {
		data := hostile(1, limits.MaxLineParameters/2)
		counts := counting(t, func() {
			if _, err := ReadWith(data, limits); err != nil {
				t.Fatal(err)
			}
		})
		if counts["line"] < limits.MaxLineParameters/2 {
			t.Errorf("%d values took %d steps: not every one was counted", limits.MaxLineParameters/2, counts["line"])
		}
		onePass(t, counts, data, limits.MaxLineParameters)
	})

	step(t, "a line of empty values is read only as far as its cap, in a calendar and in a feed", func(t *testing.T) {
		data := hostile(1, limits.MaxBytes-200)
		onePass(t, counting(t, func() { _, _ = ReadWith(data, limits) }), data, limits.MaxLineParameters)
		feed := hostile(1, limits.MaxFeedBytes-200)
		onePass(t, counting(t, func() { _, _ = ReadFeedWith(feed, limits) }), feed, limits.MaxLineParameters)
	})

	step(t, "writing many parameter values and much text is cheap", func(t *testing.T) {
		event := Component{Name: "VEVENT", Properties: []Property{
			{Name: "X", Params: []Parameter{{Name: "A", Values: make([]string, 3_000)}}, Value: strings.Repeat("a\n", 2_000)},
			TextProperty("SUMMARY", strings.Repeat("a,", 2_000)),
		}}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out := Write(Component{Name: "VCALENDAR", Components: []Component{event}})
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(len(out))*64+(1<<20) {
			t.Errorf("%d bytes allocated for %d written", allocated, len(out))
		}
	})
}
