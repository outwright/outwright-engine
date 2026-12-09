// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"testing"
	"time"
)

// eventsCursorSeeds are FuzzEventsCursor's seeds, run as unit cases by TestEventsCursorSeeds.
func eventsCursorSeeds(_ testing.TB, add func(text string)) {
	add(eventsCursor{From: 1, To: 3_600, Limit: 2, Offset: 2, ByPeople: true, People: []string{"maja@example.org"}}.String())
	add("v1.")
	add("v1.e30")
}

func TestEventsCursorSeeds(t *testing.T) {
	eventsCursorSeeds(t, func(text string) { checkEventsCursor(t, text) })
}

func checkEventsCursor(t *testing.T, text string) {
	c, err := readCursor(text)
	if err != nil {
		return
	}
	if c.Offset <= 0 || c.To <= c.From || time.Duration(c.To-c.From)*time.Second > maxWindow || len(c.People) > maxPeople ||
		len(c.Some) > maxCalendars {
		t.Errorf("read %+v", c)
	}
}
