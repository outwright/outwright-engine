// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

func TestDiscardingAFailedChangeBringsTheServersEventBack(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	account := model.NewAccount(model.NewAccountID(), "jk@example.org", e, e)
	account.CalDAV = "https://dav.example.org/"
	must(s.SaveAccount(ctx, account))
	must(s.ReplaceCalendars(ctx, account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Calendar"}}))
	cals, err := s.Calendars(ctx, account.ID)
	must(err)
	object := []byte(icsText(weekly))
	series, err := EventFrom(object)
	must(err)
	zone, _ := time.LoadLocation("Europe/Stockholm")
	window := store.Window{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), Zone: zone}
	_, err = s.UpsertRemoteEvent(ctx, store.RemoteEvent{Calendar: cals[0].ID, Href: "/cal/w.ics", ETag: "e1", ICS: object, Series: series}, window)
	must(err)
	all, err := s.Occurrences(ctx, window.From, window.To, nil)
	must(err)
	if len(all) == 0 {
		t.Fatal("no occurrences")
	}
	id := all[0].ID
	changed := *series.Base
	changed.Title = "The owner's"
	must(s.UpdateEvent(ctx, id, changed, series.Rule, model.EditScope{}))

	must(DiscardFailedChange(ctx, s, id))
	held, ok, err := s.Series(ctx, id)
	must(err)
	if !ok || held.Base == nil || held.Base.Title != "Standup" {
		t.Errorf("series: %+v", held.Base)
	}
}
