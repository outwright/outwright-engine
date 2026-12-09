// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
)

// Test support tests: the synthetic PNG decodes at its size, and the feed is one VCALENDAR.

func TestTheSyntheticPNGDecodes(t *testing.T) {
	for _, size := range [][2]int{{1, 1}, {3, 2}, {70_000, 1}} {
		img, err := png.Decode(bytes.NewReader(PNG(size[0], size[1])))
		if err != nil {
			t.Fatalf("%v: %v", size, err)
		}
		if got := img.Bounds(); got != image.Rect(0, 0, size[0], size[1]) {
			t.Errorf("%v: %v", size, got)
		}
	}
}

func TestTheWorkFeedIsOneCalendar(t *testing.T) {
	text := string(WorkFeed())
	if !strings.HasPrefix(text, "BEGIN:VCALENDAR\r\n") || !strings.HasSuffix(text, "END:VCALENDAR\r\n") || strings.Count(text, "BEGIN:VEVENT") != 5 {
		t.Errorf("%q", text)
	}
	if n := strings.Count(string(ManyFeed(3)), "BEGIN:VEVENT"); n != 3 {
		t.Errorf("%d events", n)
	}
}
