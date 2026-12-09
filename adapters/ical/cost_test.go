// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"runtime"
	"strings"
	"testing"
)

// What reading hostile content lines costs: the steps taken and the memory stay in proportion to
// the bytes read.

// commaLine is X;A=,,,…:v of about n bytes: one parameter with a value per comma.
func commaLine(n int) string {
	return "X;A=" + strings.Repeat(",", n) + ":v\r\n"
}

func hostileCalendar(lines, width int) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u@example.org\r\n")
	for range lines {
		b.WriteString(commaLine(width))
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return []byte(b.String())
}

// allocated is how many bytes f allocated.
func allocated(f func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// steps is the steps f took, by loop.
func steps(t *testing.T, f func()) map[string]int {
	t.Helper()
	counts := map[string]int{}
	countWork = func(loop string, n int) { counts[loop] += n }
	t.Cleanup(func() { countWork = nil })
	f()
	countWork = nil
	return counts
}

// stepMargin is how much more than one pass over its input a loop may take.
const stepMargin = 1.5

// linearLines is one step for each byte of each content line the parser reads, a line read only
// as far as its MaxLineParameters-th value: one pass.
func linearLines(data []byte) int {
	n := 0
	for line := range strings.SplitSeq(string(data), "\r\n") {
		n += min(len(line), len("X;A=")+MaxLineParameters) + 1
	}
	return n
}

// readsInOnePass checks that reading data took one pass's steps, within the margin: each byte
// copied once as its line is unfolded, and each line parsed once, as far as its cap.
func readsInOnePass(t *testing.T, counts map[string]int, data []byte) {
	t.Helper()
	if unfold := counts["unfold"]; unfold == 0 || float64(unfold) > stepMargin*float64(len(data)) {
		t.Errorf("unfolding %d bytes copied %d", len(data), unfold)
	}
	if lines, linear := counts["line"], linearLines(data); lines == 0 || float64(lines) > stepMargin*float64(linear) {
		t.Errorf("parsing took %d steps, one pass is %d", lines, linear)
	}
}

// A line of the same shape under the cap is read whole, in one pass: the measure the hostile ones
// are held to.
func TestALineOfParameterValuesUnderTheCapReadsInOnePass(t *testing.T) {
	data := hostileCalendar(1, MaxLineParameters/2)
	counts := steps(t, func() {
		if _, err := Read(data); err != nil {
			t.Fatal(err)
		}
	})
	if lines := counts["line"]; lines < MaxLineParameters/2 {
		t.Errorf("parsing %d parameter values took %d steps: not every one was counted", MaxLineParameters/2, lines)
	}
	readsInOnePass(t, counts, data)
}

func TestALineOfEmptyParameterValuesReadsCheaply(t *testing.T) {
	data := hostileCalendar(1, MaxBytes-200)
	if bytes := allocated(func() { _, _ = Read(data) }); bytes > 100<<20 {
		t.Errorf("%d MB allocated", bytes>>20)
	}
	readsInOnePass(t, steps(t, func() { _, _ = Read(data) }), data)
}

func TestAFeedOfEmptyParameterValuesReadsCheaply(t *testing.T) {
	data := hostileCalendar(7, MaxLineBytes-100)
	if len(data) > MaxFeedBytes {
		t.Fatalf("%d bytes", len(data))
	}
	if bytes := allocated(func() { _, _ = ReadFeed(data) }); bytes > 800<<20 {
		t.Errorf("%d MB allocated", bytes>>20)
	}
	readsInOnePass(t, steps(t, func() { _, _ = ReadFeed(data) }), data)
}

// manyValues is a parameter with n empty values, as a caller may build one.
func manyValues(n int) Parameter { return Parameter{Name: "A", Values: make([]string, n)} }

func TestWritingManyParameterValuesAndTextIsCheap(t *testing.T) {
	written := allocated(func() {
		event := Component{Name: "VEVENT", Properties: []Property{
			{Name: "X", Params: []Parameter{manyValues(200_000)}, Value: strings.Repeat("a\n", 100_000)},
			TextProperty("SUMMARY", strings.Repeat("a,", 100_000)),
		}}
		_ = Write(Component{Name: "VCALENDAR", Components: []Component{event}})
	})
	if written > 40<<20 {
		t.Errorf("%d MB allocated", written>>20)
	}
}

func TestALineWithTooManyParameterValuesIsLeftOut(t *testing.T) {
	for _, extra := range []int{0, 1} {
		line := "X;A=" + strings.Repeat(",", MaxLineParameters-1+extra) + ":v\r\n"
		calendar, err := Read([]byte("BEGIN:VCALENDAR\r\n" + line + "END:VCALENDAR\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		if kept := len(calendar.All("X")); kept != 1-extra {
			t.Errorf("%d over the cap: %d kept", extra, kept)
		}
	}
}
