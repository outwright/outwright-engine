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
	"unicode/utf8"

	"github.com/outwright/outwright-engine/fakes"
)

// The tests of Tests/OutwrightDAVTests/ICalendarFeedTests.swift, with the published calendar of
// fakes/synthetic.go: shaped like the file Microsoft 365 publishes, synthetic data only.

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

func TestASplitGroupsByUID(t *testing.T) {
	split := mustSplit(t, fakes.WorkFeed())
	var hrefs []string
	for _, o := range split.Objects {
		hrefs = append(hrefs, o.Href)
	}
	if !slices.Equal(hrefs, []string{"uid:d1", "uid:e1", "uid:s1"}) {
		t.Errorf("hrefs %v", hrefs)
	}
	series := object(t, split, "uid:s1")
	if len(named(series, "VEVENT")) != 2 || len(named(series, "VTIMEZONE")) != 1 {
		t.Errorf("series %v", names(series.Components))
	}
}

func TestASplitDropsAlarms(t *testing.T) {
	for _, o := range mustSplit(t, fakes.WorkFeed()).Objects {
		if bytes.Contains(o.Data, []byte("BEGIN:VALARM")) {
			t.Errorf("%s has an alarm", o.Href)
		}
	}
}

func TestASplitNamesOnlyTheZonesUsed(t *testing.T) {
	split := mustSplit(t, fakes.WorkFeed())
	if len(named(object(t, split, "uid:d1"), "VTIMEZONE")) != 0 {
		t.Error("the all-day event has a zone")
	}
	if len(named(object(t, split, "uid:e1"), "VTIMEZONE")) != 1 {
		t.Error("the review has no zone")
	}
}

func TestASplitRefusesAnEventWithoutUID(t *testing.T) {
	split := mustSplit(t, fakes.WorkFeed())
	if len(split.Refused) != 1 {
		t.Errorf("%d refused", len(split.Refused))
	}
	for _, o := range append(slices.Clone(split.Objects), split.Refused...) {
		if strings.Contains(o.Href, "t1") {
			t.Errorf("the task is %s", o.Href)
		}
	}
}

func TestASplitReadsTheName(t *testing.T) {
	if name := mustSplit(t, fakes.WorkFeed()).Name; name != "Work" {
		t.Errorf("name %q", name)
	}
}

func TestAnETagIsStable(t *testing.T) {
	first := mustSplit(t, fakes.WorkFeed())
	again := mustSplit(t, fakes.WorkFeed())
	if !slices.EqualFunc(first.Objects, again.Objects, func(a, b FeedObject) bool {
		return a.Href == b.Href && a.ETag == b.ETag && bytes.Equal(a.Data, b.Data)
	}) {
		t.Error("the same file split differently")
	}
	renamed := strings.Replace(fakes.FeedReview, "SUMMARY:Review", "SUMMARY:Review 2", 1)
	changed := mustSplit(t, fakes.Feed([]string{fakes.FeedStandup, fakes.FeedStandupMoved, renamed, fakes.FeedConference}, "Work"))
	etags := map[string]string{}
	for _, o := range first.Objects {
		etags[o.Href] = o.ETag
	}
	for _, o := range changed.Objects {
		if (etags[o.Href] == o.ETag) != (o.Href != "uid:e1") {
			t.Errorf("%s etag", o.Href)
		}
	}
}

func TestASplitCapsObjects(t *testing.T) {
	if _, err := ReadFeed(fakes.ManyFeed(MaxFeedObjects + 1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestAFeedReadsPastTheResourceCap(t *testing.T) {
	if n := len(mustSplit(t, fakes.ManyFeed(1_500)).Objects); n != 1_500 {
		t.Errorf("%d objects", n)
	}
}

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

func TestAnOversizedZoneIsLeftOut(t *testing.T) {
	split := mustSplit(t, padded(MaxFeedZoneBytes, 3))
	if len(split.Objects) != 3 {
		t.Fatalf("%d objects", len(split.Objects))
	}
	for _, o := range split.Objects {
		if bytes.Contains(o.Data, []byte("X-PAD")) {
			t.Errorf("%s has the zone", o.Href)
		}
	}
}

func TestASplitCapsTheTotalOutput(t *testing.T) {
	// Each object carries a copy of the zone: past the cap on what one file may write.
	count := MaxFeedOutputBytes/(MaxFeedZoneBytes/2) + 1
	if _, err := ReadFeed(padded(MaxFeedZoneBytes/2, count)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestEventsWithoutUIDCountTowardTheCap(t *testing.T) {
	events := make([]string, MaxFeedObjects+1)
	for i := range events {
		events[i] = fakes.FeedEvent([]string{"DTSTART:20261110T100000Z", fmt.Sprintf("SUMMARY:x%d", i)})
	}
	if _, err := ReadFeed(fakes.Feed(events, "Work")); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestTheNameIsClamped(t *testing.T) {
	split := mustSplit(t, fakes.Feed([]string{fakes.FeedReview}, strings.Repeat("N", 1_000)))
	if n := utf8.RuneCountInString(split.Name); n != FeedNameLength {
		t.Errorf("name of %d", n)
	}
}
