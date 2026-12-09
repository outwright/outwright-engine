// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
)

// Synthetic data made in tests (Sources/OutwrightFakes/SyntheticFeed.swift and SyntheticImage.swift).

// A published calendar shaped like the file Microsoft 365 publishes: one VCALENDAR, Windows time
// zone names with their VTIMEZONE, Microsoft's own properties.

// FeedZone is the Windows zone the feed's events are in.
const FeedZone = "W. Europe Standard Time"

var (
	// FeedStandup is Fridays 09:00 W. Europe from 2026-10-02 to the end of 2026, across the
	// October change.
	FeedStandup = FeedEvent([]string{"UID:s1", "DTSTAMP:20260901T000000Z", "DTSTART;TZID=" + FeedZone + ":20261002T090000",
		"DTEND;TZID=" + FeedZone + ":20261002T093000", "RRULE:FREQ=WEEKLY;UNTIL=20261231T080000Z;INTERVAL=1;BYDAY=FR;WKST=MO",
		"EXDATE;TZID=" + FeedZone + ":20261016T090000", "SUMMARY:Standup", "X-MICROSOFT-CDO-BUSYSTATUS:BUSY"})
	// FeedStandupMoved is the 2026-11-06 standup moved to 13:00.
	FeedStandupMoved = FeedEvent([]string{"UID:s1", "DTSTAMP:20260901T000000Z", "RECURRENCE-ID;TZID=" + FeedZone + ":20261106T090000",
		"DTSTART;TZID=" + FeedZone + ":20261106T130000", "DTEND;TZID=" + FeedZone + ":20261106T133000", "SUMMARY:Standup moved"})
	// FeedReview is 2026-11-10 10:00 W. Europe, with an alarm.
	FeedReview = FeedEvent([]string{"UID:e1", "DTSTAMP:20260901T000000Z", "DTSTART;TZID=" + FeedZone + ":20261110T100000",
		"DTEND;TZID=" + FeedZone + ":20261110T110000", "SUMMARY:Review", "LOCATION:Room 2"},
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM")
	// FeedConference is all day on 2026-11-20.
	FeedConference = FeedEvent([]string{"UID:d1", "DTSTAMP:20260901T000000Z", "DTSTART;VALUE=DATE:20261120", "DTEND;VALUE=DATE:20261121",
		"SUMMARY:Conference", "TRANSP:TRANSPARENT"})
	// FeedTodo is a task.
	FeedTodo = strings.Join([]string{"BEGIN:VTODO", "UID:t1", "SUMMARY:Task", "END:VTODO"}, "\r\n")
	// FeedNoUID is an event without a UID.
	FeedNoUID = FeedEvent([]string{"DTSTAMP:20260901T000000Z", "DTSTART:20261111T100000Z", "SUMMARY:Broken"})
)

// WorkFeed is the whole file: every piece above.
func WorkFeed() []byte {
	return Feed([]string{FeedStandup, FeedStandupMoved, FeedReview, FeedConference, FeedTodo, FeedNoUID}, "Work")
}

// FeedEvent is a VEVENT of these lines, with inner components after them.
func FeedEvent(lines []string, inner ...string) string {
	all := append(append(append([]string{"BEGIN:VEVENT"}, lines...), inner...), "END:VEVENT")
	return strings.Join(all, "\r\n")
}

// Feed is a published file of these components, named name, with the zone's VTIMEZONE.
func Feed(components []string, name string) []byte {
	head := []string{
		"BEGIN:VCALENDAR", "METHOD:PUBLISH", "PRODID:Microsoft Exchange Server 2010", "VERSION:2.0",
		"X-WR-CALNAME:" + name, "BEGIN:VTIMEZONE", "TZID:" + FeedZone, "BEGIN:STANDARD", "DTSTART:16010101T030000",
		"TZOFFSETFROM:+0200", "TZOFFSETTO:+0100", "RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=10",
		"END:STANDARD", "BEGIN:DAYLIGHT", "DTSTART:16010101T020000", "TZOFFSETFROM:+0100", "TZOFFSETTO:+0200",
		"RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=3", "END:DAYLIGHT", "END:VTIMEZONE",
	}
	lines := append(append(head, components...), "END:VCALENDAR")
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// ManyFeed is count one-hour events, n<i> each, from 2026-11-01 on.
func ManyFeed(count int) []byte {
	events := make([]string, count)
	for i := range events {
		events[i] = FeedEvent([]string{fmt.Sprintf("UID:n%d", i), "DTSTAMP:20260901T000000Z", "DTSTART:20261101T100000Z", fmt.Sprintf("SUMMARY:n%d", i)})
	}
	return Feed(events, "Work")
}

// PNG is a valid black 8-bit greyscale PNG of width × height pixels, uncompressed (stored
// deflate blocks), so a long thin one is a few kilobytes yet has a side past any cap.
func PNG(width, height int) []byte {
	rows := max(1, height)
	rowBytes := 1 + max(1, width)
	raw := make([]byte, rowBytes*rows)
	header := binary.BigEndian.AppendUint32(nil, clamp32(width))
	header = binary.BigEndian.AppendUint32(header, clamp32(height))
	header = append(header, 8, 0, 0, 0, 0)
	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
	out = append(out, chunk("IHDR", header)...)
	out = append(out, chunk("IDAT", zlibStored(raw))...)
	return append(out, chunk("IEND", nil)...)
}

func clamp32(n int) uint32 { return uint32(min(max(n, 0), 1<<31-1)) }

func zlibStored(data []byte) []byte {
	out := []byte{0x78, 0x01}
	for start := 0; ; {
		end := min(start+65_535, len(data))
		final := byte(0)
		if end == len(data) {
			final = 1
		}
		n := uint16(end - start)
		out = append(out, final, byte(n), byte(n>>8), byte(^n), byte(^n>>8))
		out = append(out, data[start:end]...)
		start = end
		if start >= len(data) {
			break
		}
	}
	var low, high uint32 = 1, 0
	for _, b := range data {
		low = (low + uint32(b)) % 65_521
		high = (high + low) % 65_521
	}
	return binary.BigEndian.AppendUint32(out, high<<16|low)
}

func chunk(kind string, body []byte) []byte {
	typed := append([]byte(kind), body...)
	out := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	out = append(out, typed...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(typed))
}
