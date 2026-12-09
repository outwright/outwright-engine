// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"slices"
	"strings"
	"testing"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/httpserver"
)

// allDay is a calendar object with one all-day event on the day given (yyyymmdd).
func allDay(uid, title, day string) string {
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART;VALUE=DATE:" + day, "SUMMARY:" + title, "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// A list of several days is in the order of its days, a day's all-day events first: an all-day
// event later in the week comes after the events of the days before it, in every page.
func TestTheEventsAreInTheOrderOfTheirDays(t *testing.T) {
	f := newFixture(t)
	f.caldav.PutEvent(event("a", "Thursday meeting", 2), "a", f.work)       // Thu 19 Nov 11:00 in Stockholm
	f.caldav.PutEvent(allDay("b", "Saturday off", "20261121"), "b", f.work) // Sat 21 Nov
	f.caldav.PutEvent(event("c", "Friday lunch", 27), "c", f.work)          // Fri 20 Nov 12:00
	f.caldav.PutEvent(event("d", "Saturday dinner", 58), "d", f.work)       // Sat 21 Nov 19:00
	f.caldav.PutEvent(allDay("e", "Thursday trip", "20261119"), "e", f.work)
	f.connect()
	want := []string{"Thursday trip", "Thursday meeting", "Friday lunch", "Saturday off", "Saturday dinner"}
	if got := titles(f.events(nil)); !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}
	var paged []string
	cursor := ""
	for range len(want) {
		a, res := answer[calendarcmd.EventsAnswer](f, "calendar.events", map[string]string{"limit": "2"}, cursor)
		paged = append(paged, titles(a.Events)...)
		if cursor = res.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(paged, want) {
		t.Errorf("paged %q, want %q", paged, want)
	}
}

// A subscribed calendar's name or colour is changed alone: what is not given stays.
func TestASubscriptionsNameOrColourChangesAlone(t *testing.T) {
	f := newFixture(t)
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		return httpserver.Response{Status: 200, Body: []byte(event("pub", "Published", 4))}
	})
	f.connect()
	added, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.add", map[string]string{"address": feed.URL + "/f.ics",
		"name": "Feed", "color": "#12AB34"}, "")
	recoloured, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.update", map[string]string{"calendar": added.Calendar.ID,
		"color": "#000080"}, "")
	if c := recoloured.Calendar; c.Name != "Feed" || c.Color != "#000080" {
		t.Errorf("recoloured %+v", c)
	}
	renamed, _ := answer[calendarcmd.SubscriptionAnswer](f, "subscriptions.update", map[string]string{"calendar": added.Calendar.ID,
		"name": "Renamed"}, "")
	if c := renamed.Calendar; c.Name != "Renamed" || c.Color != "#000080" {
		t.Errorf("renamed %+v", c)
	}
}

// A series' repeat is given in the words --repeat takes, and those words make the same rule again.
func TestARepeatIsReadBackInWordsThatMakeItAgain(t *testing.T) {
	for _, words := range []string{"daily", "every weekday", "weekly on tuesday, thursday, 3 times", "every 2 weeks",
		"monthly on the weekday", "yearly", "every 3 days, until 2027-01-31", "monthly"} {
		f := newFixture(t)
		f.connect()
		made, _ := answer[calendarcmd.EventAnswer](f, "calendar.create", map[string]string{"title": "Series",
			"start": "2026-11-20T10:00:00", "repeat": words}, "")
		read, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": made.Event.ID}, "")
		if read.Event.Repeat == "" {
			t.Errorf("%q: no repeat in words (rule %q)", words, read.Event.Rule)
			continue
		}
		again, _ := answer[calendarcmd.EventAnswer](f, "calendar.create", map[string]string{"title": "Again",
			"start": "2026-11-20T10:00:00", "repeat": read.Event.Repeat}, "")
		back, _ := answer[calendarcmd.EventAnswer](f, "calendar.event", map[string]string{"id": again.Event.ID}, "")
		if back.Event.Rule != read.Event.Rule {
			t.Errorf("%q: read back as %q, which makes %q, not %q", words, read.Event.Repeat, back.Event.Rule, read.Event.Rule)
		}
	}
}
