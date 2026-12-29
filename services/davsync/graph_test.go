// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
)

// TestGraphAccountSyncs is an OAuth account the coordinator syncs over Graph, and what Graph's
// failures are recorded as for it.
func TestGraphAccountSyncs(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: via the coordinator\r\nDate: Thu, 05 Nov 2026 10:00:00 +0000\r\n\r\nHi\r\n"), "INBOX")
	g, _ := withGraph(t, h)
	s := h.graphService(g.URL)
	c := h.coordinator(s)

	if !t.Run("the coordinator syncs an OAuth account's mail, calendar and contacts over Graph and asks no DAV server", func(t *testing.T) {
		home := g.AddCalendar(graphserver.Calendar{Name: "Calendar", Default: true})
		start := fixedNow.Add(24 * time.Hour).UTC()
		event, _ := json.Marshal(map[string]any{"subject": "Lunch",
			"start": map[string]any{"dateTime": start.Format("2006-01-02T15:04:05"), "timeZone": "UTC"},
			"end":   map[string]any{"dateTime": start.Add(time.Hour).Format("2006-01-02T15:04:05"), "timeZone": "UTC"}})
		g.PutEvent(event, home)
		contact, _ := json.Marshal(map[string]any{"givenName": "Via", "surname": "Coordinator"})
		g.Put(contact, "")
		c.RefreshAll(h.ctx)
		if err := c.LastError(h.account.ID); err != nil {
			t.Fatalf("last error %v", err)
		}
		folders, err := h.store.Folders(h.ctx, h.account.ID)
		h.must(err)
		inbox := 0
		for _, f := range folders {
			if f.Kind == model.FolderInbox {
				index, err := h.store.FolderIndexRange(h.ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
				h.must(err)
				inbox = len(index)
			}
		}
		held := h.occurrences(fixedNow, fixedNow.AddDate(0, 0, 30))
		contacts, err := storedContacts(h.ctx, h.store)
		h.must(err)
		if inbox != 1 || len(held) != 1 || held[0].Occurrence.Details.Title != "Lunch" || len(contacts) != 1 || contacts[0].Details.Name() != "Via Coordinator" {
			t.Errorf("%d in the Inbox, %d events, %d contacts", inbox, len(held), len(contacts))
		}
		if len(h.caldav.Requests()) != 0 || len(h.carddav.Requests()) != 0 {
			t.Errorf("CalDAV %d, CardDAV %d", len(h.caldav.Requests()), len(h.carddav.Requests()))
		}
	}) {
		return
	}

	if !t.Run("a refused Graph calendars call never holds the calendars, and a Graph failure is the account's error by its code", func(t *testing.T) {
		g.FailNext(403)
		if err := s.Refresh(h.ctx, h.account); err == nil {
			t.Fatal("the refused calendar's sync did not fail")
		}
		before := len(g.Requests())
		_ = s.Refresh(h.ctx, h.account)
		if len(g.Requests()) == before {
			t.Error("the next pass asked Graph nothing")
		}
		for range lasting(429) {
			g.FailNext(429)
		}
		var se *mail.SyncError
		if err := s.Refresh(h.ctx, h.account); !errors.As(err, &se) || se.Code() != "graph.throttled" {
			t.Fatalf("err = %v", err)
		}
		// A calendar over Graph with contacts over CardDAV fails by the calendar's code too.
		h.account.ContactsVia = model.ContactsViaCardDAV
		h.must(h.store.SaveAccount(h.ctx, h.account))
		for range lasting(429) {
			g.FailNext(429)
		}
		if err := s.Refresh(h.ctx, h.account); !errors.As(err, &se) || se.Code() != "graph.throttled" {
			t.Fatalf("calendar: err = %v", err)
		}
		h.account.ContactsVia = model.ContactsViaGraph
		h.must(h.store.SaveAccount(h.ctx, h.account))
	}) {
		return
	}

	t.Run("a Graph sign-in that is gone is the account's needs-sign-in, and an account without a Graph address syncs nothing", func(t *testing.T) {
		before := len(g.Requests())
		if err := h.service().Refresh(h.ctx, h.account); err != nil || len(g.Requests()) != before {
			t.Errorf("a service without Graph: %v, %d requests", err, len(g.Requests())-before)
		}
		g.SetAcceptedTokens([]string{})
		if err := s.Refresh(h.ctx, h.account); !errors.Is(err, mail.ErrNeedsSignIn) {
			t.Fatalf("err = %v", err)
		}
	})
}
