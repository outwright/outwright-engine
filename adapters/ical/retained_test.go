// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// What a read keeps alive stays in proportion to the bytes read, however short the lines.

// hostileFeed is a published calendar of about size bytes: lines with perLine bare parameters
// (X;A;A;…:v), as many as the read's entries allow when fitting, else to fill the size; the
// rest long text lines.
func hostileFeed(size, perLine int, fitting bool) []byte {
	line := "X" + strings.Repeat(";A", perLine) + ":v\r\n"
	lines := size / len(line)
	if fitting {
		lines = min(lines, (size/EntryBytes)/(perLine+1)*9/10)
	}
	pad := "DESCRIPTION:" + strings.Repeat("x", 60_000) + "\r\n"
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n")
	properties := 0
	add := func(text string) {
		if properties%MaxProperties == 0 {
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

// retained is the heap read keeps alive.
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

func TestAHostileFeedKeepsNoMoreThanItsSize(t *testing.T) {
	// Parameters keep under four times their bytes; the shortest property lines (X:v) cost a
	// property's fields each, some five times.
	bounds := map[int]uint64{MaxLineParameters: 4, 100: 4, 10: 4, 1: 6, 0: 6}
	for perLine, bound := range bounds {
		for _, fitting := range []bool{false, true} {
			data := hostileFeed(MaxFeedBytes-1024, perLine, fitting)
			var err error
			live := retained(func() any {
				c, e := ReadPublished(data)
				err = e
				return c
			})
			t.Logf("%d per line, fitting %v: %d MB read, %d MB kept, %v", perLine, fitting, len(data)>>20, live>>20, err)
			if err != nil && (fitting || !errors.Is(err, ErrTooLarge)) {
				t.Errorf("%d per line, fitting %v: %v", perLine, fitting, err)
			}
			if live > bound*uint64(len(data)) {
				t.Errorf("%d per line, fitting %v: %d MB kept for %d MB", perLine, fitting, live>>20, len(data)>>20)
			}
		}
	}
}

func TestAFeedOfTheShortestRealEventsIsRead(t *testing.T) {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n")
	for i := range MaxFeedObjects {
		b.WriteString("BEGIN:VEVENT\r\nUID:" + strconv.Itoa(i) + "\r\nDTSTART;VALUE=DATE:20260101\r\nSUMMARY:X\r\nEND:VEVENT\r\n")
	}
	b.WriteString("END:VCALENDAR\r\n")
	split, err := ReadFeed([]byte(b.String()))
	if err != nil || len(split.Objects) != MaxFeedObjects {
		t.Errorf("%d objects, %v", len(split.Objects), err)
	}
}
