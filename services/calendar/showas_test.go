// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// The port of Tests/OutwrightSyncTests/EventShowAsTests.swift: Show as and Private written to
// iCalendar and read back. Its two Graph tests are with the Graph sync's.

func showAsDetails(showAs model.ShowAs, private bool) model.EventDetails {
	return model.EventDetails{
		Title: "Planning", Start: stockholm(2026, 11, 12, 9), End: stockholm(2026, 11, 12, 10),
		ShowAs: showAs, IsPrivate: private,
	}
}

func writtenOver(t *testing.T, edit model.EventEdit, held *ical.Component) ical.Component {
	t.Helper()
	return roundTrip(t, Apply(edit, held, "show@example.org", []string{"jk@example.org"}))
}

func TestShowAsRoundTripsThroughICalendar(t *testing.T) {
	for _, showAs := range []model.ShowAs{model.ShowAsBusy, model.ShowAsFree, model.ShowAsTentative, model.ShowAsAway} {
		made := writtenOver(t, creating(showAsDetails(showAs, false), nil), nil)
		if got := firstSeries(t, made).Base.ShowAs; got != showAs {
			t.Errorf("%v read back as %v", showAs, got)
		}
		// Readers that know only TRANSP still see whether the time is taken.
		want := "OPAQUE"
		if showAs == model.ShowAsFree {
			want = "TRANSPARENT"
		}
		if got := value(events(made)[0], "TRANSP"); got != want {
			t.Errorf("%v: TRANSP %q", showAs, got)
		}
	}
	// Changed from tentative to free, both properties follow.
	tentative := writtenOver(t, creating(showAsDetails(model.ShowAsTentative, false), nil), nil)
	free := writtenOver(t, update(showAsDetails(model.ShowAsFree, false), nil, nil), &tentative)
	if got := firstSeries(t, free).Base.ShowAs; got != model.ShowAsFree {
		t.Errorf("free read back as %v", got)
	}
}

func TestShowAsIsReadFromTRANSPAloneAndKeepsOtherProperties(t *testing.T) {
	held := readCalendar(t, []string{
		"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
		"BEGIN:VEVENT", "UID:show@example.org", "DTSTAMP:20261101T080000Z",
		"DTSTART:20261112T080000Z", "DTEND:20261112T090000Z", "SUMMARY:Lunch", "TRANSP:TRANSPARENT",
		"X-EXAMPLE-KEPT:yes", "END:VEVENT", "END:VCALENDAR",
	})
	base := *firstSeries(t, held).Base
	if base.ShowAs != model.ShowAsFree {
		t.Errorf("show as: %v", base.ShowAs)
	}
	base.Title = "Long lunch"
	edited := writtenOver(t, update(base, nil, nil), &held)
	if value(events(edited)[0], "X-EXAMPLE-KEPT") != "yes" {
		t.Error("X-EXAMPLE-KEPT lost")
	}
	if got := firstSeries(t, edited).Base.ShowAs; got != model.ShowAsFree {
		t.Errorf("show as after the edit: %v", got)
	}
}

func TestPrivateRoundTrips(t *testing.T) {
	made := writtenOver(t, creating(showAsDetails(model.ShowAsBusy, true), nil), nil)
	if value(events(made)[0], "CLASS") != "PRIVATE" {
		t.Error("no CLASS:PRIVATE")
	}
	base := *firstSeries(t, made).Base
	if !base.IsPrivate {
		t.Fatal("not private read back")
	}
	base.IsPrivate = false
	opened := writtenOver(t, update(base, nil, nil), &made)
	if firstSeries(t, opened).Base.IsPrivate {
		t.Error("still private")
	}
	plain := writtenOver(t, creating(showAsDetails(model.ShowAsBusy, false), nil), nil)
	if firstSeries(t, plain).Base.IsPrivate {
		t.Error("a plain event read as private")
	}
}
