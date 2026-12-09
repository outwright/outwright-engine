// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package ical

import (
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

func FuzzRead(f *testing.F) {
	for _, fixture := range readFixtures() {
		if len(fixture) < 10_000 {
			f.Add(fixture)
		}
	}
	f.Add(ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "ATTACH;FMTTYPE=\"text/plain\":x", "END:VEVENT", "END:VCALENDAR"))
	f.Fuzz(func(t *testing.T, data []byte) { checkRead(t, data) })
}

func FuzzReadFeed(f *testing.F) {
	f.Add(fakes.WorkFeed())
	f.Add(fakes.Feed([]string{fakes.FeedReview}, "Name"))
	f.Fuzz(func(t *testing.T, data []byte) { checkFeed(t, data) })
}
