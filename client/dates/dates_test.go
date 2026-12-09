// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dates

import (
	"testing"
	"time"
)

// A day or a time as a person writes it becomes the day or the wall time the daemon takes (the
// clock it names, no offset); what the daemon takes already passes as it is.
func TestADayOrATimeAsAPersonWritesIt(t *testing.T) {
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Fatal(err)
	}
	// Tuesday 24 November 2026, 15:30 in Stockholm.
	now := time.Date(2026, 11, 24, 15, 30, 0, 0, stockholm)
	for word, want := range map[string]string{
		"today": "2026-11-24", "Tomorrow": "2026-11-25", "tuesday": "2026-11-24", "wed": "2026-11-25",
		"FRI": "2026-11-27", "friday": "2026-11-27", "mon": "2026-11-30",
		"2026-12-01": "2026-12-01", "2026-12-01 09:15": "2026-12-01T09:15:00",
		"friday 10:00": "2026-11-27T10:00:00", "10:00": "2026-11-24T10:00:00", "9:05": "2026-11-24T09:05:00",
		"2026-07-01 08:00": "2026-07-01T08:00:00", "2026-11-27T10:00:00Z": "2026-11-27T10:00:00Z",
		"2026-11-27T10:00:00": "2026-11-27T10:00:00",
	} {
		got, err := Parse(word, now)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", word, got, err, want)
		}
	}
	for _, word := range []string{"", "fr", "someday", "fredag", "2026-13-01", "25:00", "10:60", "friday 10", "next week", "2026-11-27 10:00 extra"} {
		if got, err := Parse(word, now); err == nil {
			t.Errorf("%q: took it as %q", word, got)
		}
	}
}
