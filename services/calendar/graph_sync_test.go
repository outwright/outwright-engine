// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
)

// TestGraphCalendar is one OAuth account whose calendars are on a fake Graph: they come in by sync,
// the owner's changes and answers go out through the queue, and Graph's trouble is met. Every step
// has a calendar and titles of its own, so what a step leaves does not reach the next.
func TestGraphCalendar(t *testing.T) {
	h := withGraphCalendar(t)
	s := h.shared
	// sync is a sync that must succeed.
	sync := func() { t.Helper(); h.must(s.Sync(h.ctx)) }

	if !t.Run("the series' change keys are asked for side by side, never more than four at once", func(t *testing.T) {
		home := h.graph.AddCalendar(graphserver.Calendar{Name: "Many series"})
		for i := range 8 {
			h.graph.PutEvent(graphEvent("Many "+string(rune('a'+i)), "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
		}
		gate := &heldKeys{next: graph.NewHTTPClient(lineconn.Options{}).Transport, in: make(chan chan struct{}, 8), release: make(chan struct{})}
		t.Cleanup(func() { close(gate.release) })
		gated := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
			HTTP: &http.Client{Transport: gate}, Now: func() time.Time { return graphNow }, Zone: func() *time.Location { return graphStockholm }})
		t.Cleanup(gated.Retire)
		synced := make(chan error, 1)
		go func() { synced <- gated.Sync(h.ctx) }()
		var waiting []chan struct{}
		for left := 8; left > 0; left-- {
			wait.Until(t, "the series' keys asked side by side", func() bool { return gate.out() == min(4, left) })
			for len(waiting) < gate.out() {
				waiting = append(waiting, wait.Recv(t, "a key held", gate.in))
			}
			close(waiting[0])
			waiting = waiting[1:]
		}
		h.must(wait.Recv(t, "the sync's end", synced))
		if most := gate.most(); most < 2 || most > 4 {
			t.Errorf("%d at once", most)
		}
		if n := len(h.titled("Many a")) + len(h.titled("Many h")); n != 8 {
			t.Errorf("%d held of the first and the last", n)
		}
	}) {
		return
	}

	if !t.Run("calendars arrive with colour, the default first and read-only marked; events in the window are stored, unchanged ones not fetched again", func(t *testing.T) {
		h.graph.AddCalendar(graphserver.Calendar{Name: "Holidays", ReadOnly: true})
		main := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar", Color: "#2f6fdb", Default: true})
		lunch := h.graph.PutEvent(graphEvent("Window lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), main)
		h.graph.PutEvent(graphEvent("Long ago", "2020-03-04T11:00:00", "2020-03-04T12:00:00", nil), main)
		series := h.graph.PutEvent(graphEvent("Window standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), main)
		sync()
		cals, err := h.store.Calendars(h.ctx, h.account.ID)
		h.must(err)
		if len(cals) != 3 || cals[0].Name != "Calendar" || cals[1].Name != "Holidays" || cals[2].Name != "Many series" ||
			cals[0].Href != "me/calendars/"+main || cals[0].Color != 0x2F6FDB || cals[0].IsReadOnly || !cals[1].IsReadOnly {
			t.Fatalf("calendars %+v", cals)
		}
		got := h.titled("Window lunch")
		if len(h.titled("Window standup")) != 4 || len(got) != 1 || !got[0].start.Equal(graphUTC("2026-03-04T11:00:00Z")) || len(h.titled("Long ago")) != 0 {
			t.Fatalf("held %v", h.held())
		}
		sync()
		if h.eventGets(lunch) != 1 || h.eventGets(series) != 1 {
			t.Fatalf("gets %d %d", h.eventGets(lunch), h.eventGets(series))
		}
		h.graph.EditEvent(lunch, "subject", "Window dinner")
		sync()
		if h.eventGets(lunch) != 2 || h.eventGets(series) != 1 || len(h.titled("Window dinner")) != 1 {
			t.Errorf("gets %d %d", h.eventGets(lunch), h.eventGets(series))
		}
		// Only the window is listed, never everything the calendar has held.
		for _, r := range h.graph.Requests() {
			if strings.Contains(r.Path, "calendars/"+main+"/events") {
				t.Errorf("listed: %s", r.Path)
			}
		}
	}) {
		return
	}

	if !t.Run("a series follows what Graph does to its occurrences, and an event Graph no longer shows is removed unless the owner changed it", func(t *testing.T) {
		home := h.graph.AddCalendar(graphserver.Calendar{Name: "Changes"})
		series := h.graph.PutEvent(graphEvent("Moving standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
		gone := h.graph.PutEvent(graphEvent("Gone lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
		kept := h.graph.PutEvent(graphEvent("Kept lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
		odd := h.graph.PutEvent(graphEvent("Odd", "2026-03-02T08:00:00", "2026-03-02T09:00:00", map[string]any{"recurrence": map[string]any{
			"pattern": map[string]any{"type": "lunar", "interval": 1},
			"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 3}}}), home)
		sync()
		sync()
		if h.eventGets(odd) != 1 || len(h.titled("Odd")) != 0 {
			t.Errorf("an unreadable event was fetched %d times, held %v", h.eventGets(odd), h.titled("Odd"))
		}
		// A cancelled occurrence and a moved one refetch the series.
		h.graph.CancelOccurrence(series, "2026-03-09")
		h.graph.AddException(series, graphUTC("2026-03-16T08:00:00Z"), gJSON(map[string]any{"subject": "Moving standup later",
			"start": gTime("2026-03-16T10:00:00"), "end": gTime("2026-03-16T10:15:00")}))
		sync()
		later := h.titled("Moving standup later")
		if len(h.titled("Moving standup"))+len(later) != 3 || len(later) != 1 || !later[0].start.Equal(graphUTC("2026-03-16T10:00:00Z")) {
			t.Errorf("held %v", h.held())
		}
		for _, o := range h.titled("Moving standup") {
			if o.start.Equal(graphUTC("2026-03-09T08:00:00Z")) {
				t.Error("the cancelled one is held")
			}
		}
		// Gone from Graph: removed, unless the owner has an unsent change on it.
		e := h.heldEvent("Kept lunch")
		edited := e.Occurrence.Details
		edited.Title = "Kept mine"
		h.must(h.store.UpdateEvent(h.ctx, e.ID, edited, nil, model.EditScope{}))
		h.graph.RemoveEvent(gone)
		h.graph.RemoveEvent(kept)
		_ = s.Sync(h.ctx)
		if len(h.titled("Gone lunch")) != 0 || len(h.titled("Kept mine")) != 1 {
			t.Errorf("held %v", h.held())
		}
		h.must(h.store.DeleteEvent(h.ctx, h.heldEvent("Kept mine").ID, model.EditScope{}))
		_ = s.Sync(h.ctx)
	}) {
		return
	}

	if !t.Run("the owner's create, edit, answer-free changes and deletes reach Graph", func(t *testing.T) {
		ids := h.begin("Queue", h.lunch("Q lunch"), h.lunch("Q gone"), h.standup("Q standup"), graphEvent("Q tea", "2026-03-05T15:00:00", "2026-03-05T15:30:00", nil))

		// Create: held and editable; a lost answer is found by its marker and not made twice; a series gets its pattern.
		_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Q plan"), nil, h.calendarID())
		h.must(err)
		h.graph.DropAnswerOfNextPost()
		_ = s.Sync(h.ctx)
		sync()
		plans := 0
		for _, raw := range h.graph.AllEventsJSON() {
			if object(t, raw)["subject"] == "Q plan" {
				plans++
			}
		}
		if plans != 1 || h.pendingChanges() != 0 || !h.heldEvent("Q plan").IsEditable {
			t.Fatalf("%d on Graph, %d pending", plans, h.pendingChanges())
		}
		_, err = h.store.CreateEvent(h.ctx, newGraphEvent("Q weekly"), rule(model.RecurrenceRule{Freq: model.Weekly, Count: count(3)}), h.calendarID())
		h.must(err)
		sync()
		for _, raw := range h.graph.AllEventsJSON() {
			if made := object(t, raw); made["subject"] == "Q weekly" {
				recurrence, _ := made["recurrence"].(map[string]any)
				if rng, _ := recurrence["range"].(map[string]any); rng["type"] != "numbered" {
					t.Errorf("range %v", rng)
				}
			}
		}
		if len(h.titled("Q weekly")) != 3 {
			t.Errorf("%d held", len(h.titled("Q weekly")))
		}
		never, err := h.store.CreateEvent(h.ctx, newGraphEvent("Q never"), nil, h.calendarID())
		h.must(err)
		h.must(h.store.DeleteEvent(h.ctx, never, model.EditScope{}))
		before := len(h.graph.Requests())
		h.must(s.RunChanges(h.ctx))
		if len(h.graph.Requests()) != before || h.pendingChanges() != 0 {
			t.Errorf("a create deleted unsent made %d requests", len(h.graph.Requests())-before)
		}

		// Update sends only what changed, with the version it holds; a server change of the same event is a conflict.
		h.rename(h.heldEvent("Q lunch"), "Q dinner")
		sync()
		patch := h.last(http.MethodPatch)
		if patch.Header.Get("If-Match") != `W/"ck1"` || !reflect.DeepEqual(bodyKeys(object(t, patch.Body)), []string{"subject"}) ||
			h.serverEvent(ids[0])["subject"] != "Q dinner" || h.pendingChanges() != 0 {
			t.Errorf("patch %s %s", patch.Header.Get("If-Match"), patch.Body)
		}
		h.rename(h.heldEvent("Q dinner"), "Q mine")
		h.graph.EditEvent(ids[0], "subject", "Q theirs")
		sync()
		if h.heldEvent("Q theirs").Conflict == nil || h.serverEvent(ids[0])["subject"] != "Q theirs" {
			t.Error("no conflict")
		}
		h.must(h.store.DiscardEventConflict(h.ctx, h.heldEvent("Q theirs").ID))

		// An update of an event gone from Graph fails; a delete of one is done, also when it is already gone.
		h.rename(h.heldEvent("Q gone"), "Q gone mine")
		h.graph.RemoveEvent(ids[1])
		_ = s.Sync(h.ctx)
		if !h.heldEvent("Q gone mine").ChangeFailed {
			t.Error("not failed")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, h.heldEvent("Q gone mine").ID))
		h.must(h.store.DeleteEvent(h.ctx, h.heldEvent("Q theirs").ID, model.EditScope{}))
		h.must(h.store.DeleteEvent(h.ctx, h.heldEvent("Q tea").ID, model.EditScope{}))
		h.graph.RemoveEvent(ids[3])
		sync()
		if _, ok := h.graph.EventJSON(ids[0]); ok || h.pendingChanges() != 0 || len(h.titled("Q theirs"))+len(h.titled("Q tea")) != 0 {
			t.Errorf("%d pending", h.pendingChanges())
		}

		// An occurrence is patched and deleted by its instance id; a series edit after an occurrence edit is no conflict.
		second := h.occurrenceOn("Q standup", "2026-03-09T00:00:00Z")
		d := second.Occurrence.Details
		d.Title = "Q standup special"
		h.must(h.store.UpdateEvent(h.ctx, second.ID, d, nil, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
		sync()
		if p := h.last(http.MethodPatch); !strings.HasPrefix(p.Path, "/v1.0/me/events/occ."+ids[2]+".2026-03-09") ||
			len(h.titled("Q standup special")) != 1 || h.pendingChanges() != 0 {
			t.Errorf("patched %s", p.Path)
		}
		third := h.occurrenceOn("Q standup", "2026-03-16T00:00:00Z")
		h.must(h.store.DeleteEvent(h.ctx, third.ID, model.EditScope{Occurrence: third.Occurrence.RecurrenceID}))
		first := h.heldEvent("Q standup")
		series, _, err := h.store.Series(h.ctx, first.ID)
		h.must(err)
		renamed := first.Occurrence.Details
		renamed.Title = "Q daily"
		h.must(h.store.UpdateEvent(h.ctx, first.ID, renamed, series.Rule, model.EditScope{}))
		// Exchange gives the series a new version when one of its occurrences changes.
		h.graph.EditEvent(ids[2], "importance", "normal")
		sync()
		cancelled, _ := h.serverEvent(ids[2])["cancelledOccurrences"].([]any)
		if h.serverEvent(ids[2])["subject"] != "Q daily" || !reflect.DeepEqual(cancelled, []any{"OID." + ids[2] + ".2026-03-16"}) ||
			h.heldEvent("Q daily").Conflict != nil || h.pendingChanges() != 0 {
			t.Errorf("subject %v, cancelled %v", h.serverEvent(ids[2])["subject"], cancelled)
		}
		// An occurrence already cancelled on Graph is a delete that is done.
		fourth := h.occurrenceOn("Q daily", "2026-03-23T00:00:00Z")
		h.must(h.store.DeleteEvent(h.ctx, fourth.ID, model.EditScope{Occurrence: fourth.Occurrence.RecurrenceID}))
		h.graph.CancelOccurrence(ids[2], "2026-03-23")
		sync()
		if h.pendingChanges() != 0 || h.heldEvent("Q daily").ChangeFailed {
			t.Errorf("%d pending", h.pendingChanges())
		}
	}) {
		return
	}

	if !t.Run("an all-day series' occurrence is found by its date from a zone west and one far east of UTC", func(t *testing.T) {
		for _, zone := range []string{"America/Los_Angeles", "Pacific/Kiritimati"} {
			home := h.graph.AddCalendar(graphserver.Calendar{Name: "All day " + zone})
			title := "Holiday " + zone
			series := h.graph.PutEvent(graphEvent(title, "2026-03-02T00:00:00", "2026-03-03T00:00:00", with(graphWeekly(), map[string]any{"isAllDay": true})), home)
			away := h.syncerIn(h.account, mustZone(zone))
			h.must(away.Sync(h.ctx))
			all, err := h.store.Occurrences(h.ctx, graphNow.AddDate(0, 0, -30), graphNow.AddDate(0, 0, 60), nil)
			h.must(err)
			var second *model.CalendarEvent
			for i, o := range all {
				if r := o.Occurrence.RecurrenceID; r != nil && *r == model.DateOnly(2026, 3, 9) && o.Occurrence.Details.Title == title {
					second = &all[i]
				}
			}
			if second == nil {
				t.Fatalf("%s: no occurrence on the 9th", zone)
			}
			h.must(h.store.DeleteEvent(h.ctx, second.ID, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
			h.must(away.Sync(h.ctx))
			if got := h.serverEvent(series)["cancelledOccurrences"]; !reflect.DeepEqual(got, []any{"OID." + series + ".2026-03-09"}) {
				t.Errorf("%s: cancelled %v", zone, got)
			}
		}
	}) {
		return
	}

	if !t.Run("answers go to Graph, which answers the organiser itself", func(t *testing.T) {
		weeklyGuest := with(graphWeekly(), map[string]any{"isOrganizer": false,
			"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"}},
			"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": h.account.Email}, "type": "required"}}})
		ids := h.begin("Answers", h.invitation("A accept", nil), h.invitation("A comment", nil), h.invitation("A decline", nil),
			h.invitation("A reminder", nil), h.invitation("A gone", nil), h.invitation("A delegate", nil),
			h.invitation("A silent", map[string]any{"responseRequested": false}),
			graphEvent("A series", "2026-03-02T08:00:00", "2026-03-02T08:15:00", weeklyGuest))
		// An answer, with and without a reply, a comment on one line, and the organiser's own copy of it.
		h.must(h.store.Respond(h.ctx, h.heldEvent("A accept").ID, model.ResponseAccepted, model.EditScope{}, true, ""))
		sync()
		post := h.last(http.MethodPost)
		if !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[0]+"/accept") || object(t, post.Body)["sendResponse"] != true {
			t.Errorf("post %s %s", post.Path, post.Body)
		}
		if own, _ := model.OwnAttendee(h.heldEvent("A accept").Occurrence.Details, []string{h.account.Email}); own.Response != model.ResponseAccepted || h.pendingChanges() != 0 {
			t.Errorf("own %+v, %d pending", own, h.pendingChanges())
		}
		if n, err := h.store.PendingCount(h.ctx, h.account.ID); err != nil || n != 0 {
			t.Errorf("%d mail actions: Graph answers the organiser itself", n)
		}
		h.must(h.store.Respond(h.ctx, h.heldEvent("A comment").ID, model.ResponseTentative, model.EditScope{}, true, "Maybe\nlate"))
		sync()
		if comment, _ := object(t, h.last(http.MethodPost).Body)["comment"].(string); !strings.Contains(comment, "Maybe") || strings.Contains(comment, "\n") {
			t.Errorf("comment %q", comment)
		}
		declined := h.heldEvent("A decline").ID
		h.must(h.store.Respond(h.ctx, declined, model.ResponseDeclined, model.EditScope{}, false, ""))
		sync()
		post = h.last(http.MethodPost)
		if !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[2]+"/decline") || object(t, post.Body)["sendResponse"] != false {
			t.Errorf("post %s %s", post.Path, post.Body)
		}
		sync()
		if _, ok, err := h.store.Series(h.ctx, declined); err != nil || ok {
			t.Error("a declined meeting Graph took out of the calendar is still held")
		}
		// An occurrence is answered by its instance id.
		second := h.occurrenceOn("A series", "2026-03-09T00:00:00Z")
		h.must(h.store.Respond(h.ctx, second.ID, model.ResponseTentative, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}, true, ""))
		sync()
		if p := h.last(http.MethodPost); !strings.HasPrefix(p.Path, "/v1.0/me/events/occ."+ids[7]+".2026-03-09/tentativelyAccept") || h.pendingChanges() != 0 {
			t.Errorf("post %s", p.Path)
		}
		// The own reminder is patched, and removed again.
		h.must(h.store.SetOwnReminder(h.ctx, h.heldEvent("A reminder").ID, count(30), model.EditScope{}))
		sync()
		if patch := object(t, h.last(http.MethodPatch).Body); patch["reminderMinutesBeforeStart"] != float64(30) || patch["isReminderOn"] != true {
			t.Errorf("patch %v", patch)
		}
		h.must(h.store.SetOwnReminder(h.ctx, h.heldEvent("A reminder").ID, nil, model.EditScope{}))
		sync()
		if h.serverEvent(ids[3])["isReminderOn"] != false || h.heldEvent("A reminder").Occurrence.Details.Reminder != nil {
			t.Error("the reminder stayed")
		}
		// A meeting gone from Graph is a decline that is done; an answer Graph has no action for fails with nothing sent;
		// one the organiser wants no response to is given without one.
		gone := h.heldEvent("A gone").ID
		h.must(h.store.Respond(h.ctx, gone, model.ResponseDeclined, model.EditScope{}, true, ""))
		h.graph.RemoveEvent(ids[4])
		sync()
		if _, ok, err := h.store.Series(h.ctx, gone); err != nil || ok {
			t.Error("a declined meeting that is gone is still held")
		}
		posts := len(h.requestsOf(http.MethodPost))
		h.must(h.store.Respond(h.ctx, h.heldEvent("A delegate").ID, model.ResponseDelegated, model.EditScope{}, true, ""))
		_ = s.Sync(h.ctx)
		if len(h.requestsOf(http.MethodPost)) != posts || !h.heldEvent("A delegate").ChangeFailed {
			t.Error("a delegated answer was sent, or not failed")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, h.heldEvent("A delegate").ID))
		h.must(h.store.Respond(h.ctx, h.heldEvent("A silent").ID, model.ResponseAccepted, model.EditScope{}, true, ""))
		sync()
		if object(t, h.last(http.MethodPost).Body)["sendResponse"] != false || h.pendingChanges() != 0 {
			t.Error("a response was asked for")
		}
		// A proposal goes with the answer, a forward calls forward.
		proposal := model.EventProposal{Start: stockholm(2026, 3, 5, 10), End: stockholm(2026, 3, 5, 11), Note: "Thursday?"}
		h.must(h.store.Propose(h.ctx, h.heldEvent("A comment").ID, model.ResponseTentative, model.EditScope{}, true, "", proposal))
		sync()
		post = h.last(http.MethodPost)
		body := object(t, post.Body)
		proposed, _ := body["proposedNewTime"].(map[string]any)
		if start, _ := proposed["start"].(map[string]any); !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[1]+"/tentativelyAccept") ||
			start["dateTime"] != "2026-03-05T09:00:00" || body["comment"] != "Thursday?" {
			t.Errorf("post %s %s", post.Path, post.Body)
		}
		h.must(h.store.QueueForward(h.ctx, h.heldEvent("A comment").ID, []string{"cy@example.org"}, "FYI", model.EditScope{}))
		sync()
		if post = h.last(http.MethodPost); !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[1]+"/forward") || object(t, post.Body)["comment"] != "FYI" {
			t.Errorf("post %s %s", post.Path, post.Body)
		}
		// An edit after an answer matches Graph's new version of the event, not the one held before.
		client, ok, err := s.client(h.ctx)
		if err != nil || !ok {
			t.Fatalf("client: %v %v", ok, err)
		}
		held, ok, err := client.Event(h.ctx, ids[1])
		if err != nil || !ok {
			t.Fatalf("event: %v %v", ok, err)
		}
		target := s.targetOf(held)
		target.id = ids[1]
		local, _, err := h.store.Series(h.ctx, h.heldEvent("A comment").ID)
		h.must(err)
		h.must(s.apply(h.ctx, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseAccepted}, &target, local, client))
		d := *local.Base
		d.Title = "A comment renamed"
		h.must(s.apply(h.ctx, model.EventEdit{Kind: model.EditUpdate, Details: &d}, &target, local, client))
		if h.serverEvent(ids[1])["subject"] != "A comment renamed" {
			t.Errorf("subject %v", h.serverEvent(ids[1])["subject"])
		}
	}) {
		return
	}

	if !t.Run("a change Graph itself made to the event is no conflict unless it is the owner's field, and keeping mine clears a conflict", func(t *testing.T) {
		ids := h.begin("Versions", h.lunch("V soon"), h.lunch("V guest"), h.lunch("V field"), h.lunch("V keep"), h.lunch("V other"),
			graphEvent("V notes", "2026-03-04T11:00:00", "2026-03-04T12:00:00", map[string]any{"body": map[string]any{"contentType": "text", "content": "Agenda\n"}}),
			h.standup("V standup"), h.standup("V occurrences"), h.standup("V rule"))
		// Soon after a create Exchange gives the event a new change key on its own.
		_, err := h.store.CreateEvent(h.ctx, newGraphEvent("V made"), nil, h.calendarID())
		h.must(err)
		sync()
		var made string
		for _, raw := range h.graph.AllEventsJSON() {
			if o := object(t, raw); o["subject"] == "V made" {
				made, _ = o["id"].(string)
			}
		}
		h.graph.TouchEvent(made)
		h.change(h.heldEvent("V made"), func(d *model.EventDetails) { d.Title = "V made B"; movedToThree(d) })
		sync()
		if h.serverEvent(made)["subject"] != "V made B" || !strings.HasPrefix(h.startOn(made), "2026-03-04T15:00") || h.heldEvent("V made B").Conflict != nil {
			t.Errorf("server has %v at %s", h.serverEvent(made)["subject"], h.startOn(made))
		}
		// A guest's answer moves the change key: the organiser's new time goes through and the answer stays.
		h.graph.AnswerAsGuest(ids[1], "a@example.org", "accepted")
		h.change(h.heldEvent("V guest"), movedToThree)
		sync()
		if !strings.HasPrefix(h.startOn(ids[1]), "2026-03-04T15:00") || h.heldEvent("V guest").Conflict != nil ||
			h.guestResponse(ids[1], "a@example.org") != "accepted" || h.pendingChanges() != 0 {
			t.Errorf("start %s", h.startOn(ids[1]))
		}
		// The same field changed to something else is still a conflict; keeping mine sends it over the server's version.
		h.change(h.heldEvent("V field"), func(d *model.EventDetails) { d.Title = "V field mine"; movedToThree(d) })
		h.graph.EditEvent(ids[2], "subject", "V field theirs")
		sync()
		conflicted := h.heldEvent("V field theirs")
		if conflicted.Conflict == nil || h.serverEvent(ids[2])["subject"] != "V field theirs" || strings.HasPrefix(h.startOn(ids[2]), "2026-03-04T15:00") {
			t.Fatalf("no conflict: server has %v at %s", h.serverEvent(ids[2])["subject"], h.startOn(ids[2]))
		}
		h.graph.AnswerAsGuest(ids[2], "a@example.org", "accepted")
		h.must(h.store.ApplyEventConflictAgain(h.ctx, conflicted.ID))
		sync()
		if h.serverEvent(ids[2])["subject"] != "V field mine" || !strings.HasPrefix(h.startOn(ids[2]), "2026-03-04T15:00") ||
			h.guestResponse(ids[2], "a@example.org") != "accepted" || h.heldEvent("V field mine").Conflict != nil || h.pendingChanges() != 0 {
			t.Errorf("server has %v at %s", h.serverEvent(ids[2])["subject"], h.startOn(ids[2]))
		}
		// The guest's answer already in the conflict when the owner keeps theirs.
		h.change(h.heldEvent("V keep"), func(d *model.EventDetails) { d.Title = "V keep mine" })
		h.graph.AnswerAsGuest(ids[3], "a@example.org", "accepted")
		h.graph.EditEvent(ids[3], "subject", "V keep theirs")
		sync()
		h.must(h.store.ApplyEventConflictAgain(h.ctx, h.heldEvent("V keep theirs").ID))
		sync()
		if h.serverEvent(ids[3])["subject"] != "V keep mine" || h.guestResponse(ids[3], "a@example.org") != "accepted" || h.pendingChanges() != 0 {
			t.Errorf("server has %v", h.serverEvent(ids[3])["subject"])
		}
		// Another field than the owner's: both survive. Notes only trimmed are not the owner's change.
		h.rename(h.heldEvent("V other"), "V other mine")
		h.graph.EditEvent(ids[4], "location", map[string]any{"displayName": "Room 4"})
		h.change(h.heldEvent("V notes"), func(d *model.EventDetails) { d.Title = "V notes mine"; d.Notes = "Agenda" })
		h.graph.EditEvent(ids[5], "body", map[string]any{"contentType": "text", "content": "New agenda"})
		sync()
		place, _ := h.serverEvent(ids[4])["location"].(map[string]any)
		body, _ := h.serverEvent(ids[5])["body"].(map[string]any)
		if held := h.heldEvent("V other mine"); h.serverEvent(ids[4])["subject"] != "V other mine" || place["displayName"] != "Room 4" ||
			held.Conflict != nil || held.Occurrence.Details.Place != "Room 4" || body["content"] != "New agenda" ||
			h.serverEvent(ids[5])["subject"] != "V notes mine" || h.heldEvent("V notes mine").Conflict != nil || h.pendingChanges() != 0 {
			t.Errorf("server has %v in %v, notes %v", h.serverEvent(ids[4])["subject"], place, body)
		}
		// An occurrence edit after the series' change key moved goes through; over changed occurrences or a changed rule it is a conflict.
		h.seriesThenOccurrence("V standup")
		h.graph.TouchEvent(ids[6])
		sync()
		if h.serverEvent(ids[6])["subject"] != "V standup daily" || len(h.titled("V standup special")) != 1 || h.heldEvent("V standup daily").Conflict != nil || h.pendingChanges() != 0 {
			t.Errorf("server has %v", h.serverEvent(ids[6])["subject"])
		}
		h.seriesThenOccurrence("V occurrences")
		h.graph.AddException(ids[7], graphUTC("2026-03-09T08:00:00Z"), gJSON(map[string]any{"subject": "V moved"}))
		h.graph.TouchEvent(ids[7])
		h.seriesThenOccurrence("V rule")
		h.graph.EditEvent(ids[8], "recurrence", map[string]any{
			"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"},
			"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 3},
		})
		sync()
		for i, title := range map[int]string{7: "V occurrences", 8: "V rule"} {
			if h.serverEvent(ids[i])["subject"] != title || h.heldEvent(title).Conflict == nil {
				t.Errorf("%s: no conflict, server has %v", title, h.serverEvent(ids[i])["subject"])
			}
		}
	}) {
		return
	}

	if !t.Run("Graph's trouble: a refusal fails the change, trouble counts its tries, and none of it keeps the calendars from coming in", func(t *testing.T) {
		h.begin("Trouble", h.lunch("T refused"), h.lunch("T tries"), h.lunch("T first"), h.lunch("T second"), h.lunch("T busy"))
		h.rename(h.heldEvent("T refused"), "T refused mine")
		h.graph.FailNext(400)
		_ = s.Sync(h.ctx)
		if !h.heldEvent("T refused mine").ChangeFailed {
			t.Error("a refusal for good did not fail the change")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, h.heldEvent("T refused mine").ID))

		// The calendars come in while a change meets trouble.
		h.rename(h.heldEvent("T first"), "T first mine")
		cals, err := h.store.Calendars(h.ctx, h.account.ID)
		h.must(err)
		for _, c := range cals {
			if c.Name == "Trouble" {
				h.graph.PutEvent(graphEvent("T tea", "2026-03-05T15:00:00", "2026-03-05T15:30:00", nil), strings.TrimPrefix(c.Href, "me/calendars/"))
			}
		}
		h.graph.FailNext(500)
		if err := s.Sync(h.ctx); err == nil {
			t.Error("the trouble went unsaid")
		}
		if len(h.titled("T tea")) != 1 {
			t.Errorf("held %v", h.held())
		}
		sync()
		h.rename(h.heldEvent("T first mine"), "T first again")

		// Each try runs on a clock of its own: trouble counts its tries, an hour apart or ten minutes.
		clk := &clock{now: graphNow}
		timed := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
			Now: clk.Now, Zone: func() *time.Location { return graphStockholm }})
		t.Cleanup(timed.Retire)
		for _, status := range []int{503, 429, 408} {
			for range 3 * serverAttempts {
				for range lastingPost(status) {
					h.graph.FailNext(status)
				}
				_ = timed.RunChanges(h.ctx)
				clk.pass(time.Hour)
			}
			if h.heldEvent("T first again").ChangeFailed || h.pendingChanges() != 1 {
				t.Fatalf("%d failed the change (%d pending)", status, h.pendingChanges())
			}
		}
		sync()
		if h.pendingChanges() != 0 || h.heldEvent("T first again").ChangeFailed {
			t.Fatalf("not sent: %d pending", h.pendingChanges())
		}
		// A lasting 500 fails the change after hourly tries and the one behind it goes.
		ahead, behind := "T tries", "T second"
		if h.heldEvent(behind).ID < h.heldEvent(ahead).ID {
			ahead, behind = behind, ahead
		}
		first := h.heldEvent(ahead).ID
		h.rename(h.heldEvent(ahead), "T ahead")
		h.rename(h.heldEvent(behind), "T behind")
		for range 6 * (serverAttempts - 1) {
			h.graph.FailNext(500)
			_ = timed.RunChanges(h.ctx)
			clk.pass(10 * time.Minute)
			if h.eventByIDGraph(first).ChangeFailed || h.pendingChanges() != 2 {
				t.Fatalf("failed early: %d pending", h.pendingChanges())
			}
		}
		h.graph.FailNext(500)
		_ = timed.RunChanges(h.ctx)
		if !h.eventByIDGraph(first).ChangeFailed || h.pendingChanges() != 0 || h.heldEvent("T behind").ChangeFailed {
			t.Fatalf("a lasting 500 did not fail the change and send the next: %d pending", h.pendingChanges())
		}
		// Other trouble (423) counts once in ten minutes.
		h.rename(h.heldEvent("T busy"), "T locked")
		locked := h.heldEvent("T locked").ID
		for range 3 * serverAttempts {
			h.graph.FailNext(423)
			_ = timed.RunChanges(h.ctx)
			clk.pass(time.Second)
		}
		for try := 2; try < serverAttempts; try++ {
			clk.pass(10 * time.Minute)
			h.graph.FailNext(423)
			_ = timed.RunChanges(h.ctx)
			if h.eventByIDGraph(locked).ChangeFailed {
				t.Fatalf("failed at try %d", try)
			}
		}
		clk.pass(10 * time.Minute)
		h.graph.FailNext(423)
		_ = timed.RunChanges(h.ctx)
		if !h.eventByIDGraph(locked).ChangeFailed || h.pendingChanges() != 0 {
			t.Fatalf("not failed after its tries: %d pending", h.pendingChanges())
		}
	}) {
		return
	}

	if !t.Run("an invitation mail shows the meeting Exchange holds, and waits for the calendar until Exchange's copy has come down", func(t *testing.T) {
		home := h.graph.AddCalendar(graphserver.Calendar{Name: "Exchange"})
		row := h.receive(h.invitationMail())
		if state, ok := h.invitationOf(row); !ok || !state.WaitsForCalendar || state.Event != nil || h.recorded(row) || h.pendingChanges() != 0 {
			t.Fatalf("before Exchange's copy: %+v, %v", state, ok)
		}
		h.graph.PutEvent(h.exchangeCopy(), home)
		sync()
		h.must(h.intake().RetakeInvitations(h.ctx, 0, true))
		state, ok := h.invitationOf(row)
		if !h.recorded(row) || !ok || !state.WasApplied || state.WaitsForCalendar || state.Event == nil || state.Event.ID != h.heldEvent("Review").ID ||
			len(h.titled("Review")) != 1 || h.pendingChanges() != 0 {
			t.Errorf("after Exchange's copy: %+v", state)
		}
	}) {
		return
	}

	if !t.Run("the owner's change sent by a sync nobody waits for is not spaced", func(t *testing.T) {
		_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Unspaced"), nil, h.calendarID())
		h.must(err)
		sent := &writes{}
		behind := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
			HTTP: &http.Client{Transport: sent}, Now: func() time.Time { return graphNow }, Zone: func() *time.Location { return graphStockholm }})
		t.Cleanup(behind.Retire)
		h.must(behind.Sync(retry.Paced(h.ctx)))
		if sent, spaced := sent.counted(); sent == 0 || spaced != 0 {
			t.Errorf("the owner's change: %d writes, %d of them spaced", sent, spaced)
		}
	}) {
		return
	}

	t.Run("an expired delta link passes, a 403 is the owner's to settle, a 429 stops the run, a second 401 needs a sign-in, and a plain account is left alone", func(t *testing.T) {
		expired := &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindDeltaExpired, Status: http.StatusGone}}
		if expired.Code() != "graph.delta_expired" || failure.Of(expired) != model.FailurePassing {
			t.Errorf("%s is %q", expired.Code(), failure.Of(expired))
		}
		plain := h.account
		plain.Auth, plain.CalendarVia, plain.ContactsVia = model.AuthPassword, model.CalendarViaCalDAV, model.ContactsViaCardDAV
		before := len(h.graph.Requests())
		h.must(h.syncerIn(plain, graphStockholm).Sync(h.ctx))
		if n := len(h.graph.Requests()) - before; n != 0 {
			t.Errorf("%d requests for an account not over Graph", n)
		}
		h.graph.FailNext(http.StatusForbidden)
		if err := s.Sync(h.ctx); err == nil || failure.Of(err) != model.FailureOwner {
			t.Errorf("403: %v is %q", err, failure.Of(err))
		}
		for range lasting(429) {
			h.graph.FailNext(429)
		}
		var se *SyncError
		if err := s.Sync(h.ctx); !errors.As(err, &se) || se.Code() != "graph.throttled" {
			t.Errorf("429: %v", err)
		}
		h.graph.SetAcceptedTokens([]string{})
		err := h.syncer().Sync(h.ctx)
		if !errors.Is(err, &SyncError{Kind: KindNeedsSignIn}) || failure.Of(err) != model.FailureSignIn {
			t.Errorf("401: %v is %q", err, failure.Of(err))
		}
	})
}
