// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"time"

	"github.com/outwright/outwright-engine/model"
)

var (
	subNow    = time.Unix(1_793_966_400, 0).UTC()
	subWindow = Window{From: subNow.Add(-30 * 24 * time.Hour), To: subNow.Add(60 * 24 * time.Hour), Zone: time.UTC}
)

func addSubscription(f *fixture, name string) model.CalendarID {
	f.t.Helper()
	id, err := f.s.AddSubscription(ctx, fmt.Sprintf("key-%s-%d", name, time.Now().UnixNano()), "outlook.example.org", name, nil)
	f.must(err)
	return id
}

func putFeedEvent(f *fixture, cal model.CalendarID) {
	f.t.Helper()
	d := model.EventDetails{Title: "Review", Start: model.UTCTime(subNow.Add(24 * time.Hour)), End: model.UTCTime(subNow.Add(25 * time.Hour))}
	_, err := f.s.UpsertRemoteEvent(ctx, RemoteEvent{Calendar: cal, Href: "uid:e1", ETag: "x", ICS: []byte("BEGIN:VCALENDAR"), Series: single("e1", d)}, subWindow)
	f.must(err)
}

func feedEvents(f *fixture) []model.CalendarEvent {
	f.t.Helper()
	found, err := f.s.Occurrences(ctx, subWindow.From, subWindow.To, nil)
	f.must(err)
	return found
}

func subscriptions(f *fixture) []model.CalendarSubscription {
	f.t.Helper()
	subs, err := f.s.Subscriptions(ctx)
	f.must(err)
	return subs
}

// searchFixture is a calendar fixture with a wider window, now inside it.
var (
	searchNow    = utc(2027, 1, 1, 12)
	searchWindow = Window{From: utc(2026, 10, 1, 0), To: utc(2027, 4, 1, 0), Zone: time.UTC}
)

func addSearched(f *calFixture, uid string, d model.EventDetails, rule *model.RecurrenceRule) {
	f.t.Helper()
	f.remoteIn(f.cal.ID, "/cal/work/"+uid+".ics", model.EventSeries{UID: uid, Base: &d, Rule: rule}, "", searchWindow)
}

func searched(title string, start time.Time) model.EventDetails {
	return model.EventDetails{Title: title, Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}
}

func (f *calFixture) searchTitles(text string) []string {
	f.t.Helper()
	found, err := f.s.SearchEvents(ctx, text, searchNow, 10)
	f.must(err)
	return titles(found)
}

func contactNames(found []model.Contact) []string {
	var out []string
	for _, c := range found {
		out = append(out, c.Details.Name())
	}
	return out
}
