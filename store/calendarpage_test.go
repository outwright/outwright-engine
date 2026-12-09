// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// A range read walks the occurrences by start from as far back as the longest laid out: an event
// begun long before the range and still going is in it, timed or all day, and one ended before it
// is not.
func TestARangeHoldsWhatBeganLongBefore(t *testing.T) {
	f := newCalFixture(t, false)
	long := searched("Konferens", utc(2027, 1, 1, 9))
	long.End = model.UTCTime(utc(2027, 1, 12, 17))
	addSearched(f, "long", long, nil)
	days := model.EventDetails{Title: "Semester", Start: model.DateOnly(2027, 1, 2), End: model.DateOnly(2027, 1, 13)}
	addSearched(f, "days", days, nil)
	addSearched(f, "short", searched("Lunch", utc(2027, 1, 3, 12)), nil)
	addSearched(f, "inside", searched("Fika", utc(2027, 1, 10, 15)), nil)
	found, err := f.s.Occurrences(ctx, utc(2027, 1, 10, 0), utc(2027, 1, 11, 0), nil)
	f.must(err)
	if got := titles(found); !slices.Equal(got, []string{"Semester", "Konferens", "Fika"}) {
		t.Fatalf("found %v", got)
	}
}

// An event search gives one row per event, so a series repeating every day crowds out no event
// after it.
func TestADailySeriesCrowdsOutNoOtherEvent(t *testing.T) {
	f := newCalFixture(t, false)
	addSearched(f, "daily", searched("Standup", utc(2026, 10, 2, 9)), &model.RecurrenceRule{Freq: model.Daily, Interval: 1})
	addSearched(f, "retro", searched("Standup retro", utc(2027, 3, 20, 9)), nil)
	addSearched(f, "old", searched("Standup kickoff", utc(2026, 10, 1, 8)), nil)
	found, err := f.s.SearchEvents(ctx, "standup", searchNow, 10)
	f.must(err)
	if got := titles(found); !slices.Equal(got, []string{"Standup", "Standup retro", "Standup kickoff"}) {
		t.Fatalf("found %v", got)
	}
	if !found[0].Occurrence.Start.After(searchNow) || found[0].Occurrence.Start.Sub(searchNow) > 24*time.Hour {
		t.Fatalf("the series at %v", found[0].Occurrence.Start)
	}
}
