// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
)

// GraphCalendarQueueTests: the owner's changes sent to Graph.

// heldEvent is the held event titled so (its first occurrence from now on, two months ahead).
func (h *graphHarness) heldEvent(title string) model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, graphNow, graphNow.AddDate(0, 0, 60), nil)
	h.must(err)
	for _, o := range all {
		if o.Occurrence.Details.Title == title {
			return o
		}
	}
	h.t.Fatalf("no event %q in %v", title, h.held())
	return model.CalendarEvent{}
}

// occurrenceOn is the held occurrence on the day starting at from.
func (h *graphHarness) occurrenceOn(from string) model.CalendarEvent {
	h.t.Helper()
	start := graphUTC(from)
	all, err := h.store.Occurrences(h.ctx, start, start.Add(24*time.Hour), nil)
	h.must(err)
	if len(all) == 0 || all[0].Occurrence.RecurrenceID == nil {
		h.t.Fatalf("no occurrence on %s", from)
	}
	return all[0]
}

func (h *graphHarness) calendarID() model.CalendarID {
	h.t.Helper()
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	if len(cals) == 0 {
		h.t.Fatal("no calendar")
	}
	return cals[0].ID
}

func (h *graphHarness) requestsOf(method string) []graphserver.Request {
	var out []graphserver.Request
	for _, r := range h.graph.Requests() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

func (h *graphHarness) last(method string) graphserver.Request {
	h.t.Helper()
	all := h.requestsOf(method)
	if len(all) == 0 {
		h.t.Fatalf("no %s", method)
	}
	return all[len(all)-1]
}

func object(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return m
}

func (h *graphHarness) serverEvent(id string) map[string]any {
	h.t.Helper()
	data, ok := h.graph.EventJSON(id)
	if !ok {
		h.t.Fatalf("no event %s", id)
	}
	return object(h.t, data)
}

func (h *graphHarness) lunch() []byte {
	return graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", map[string]any{
		"body":      map[string]any{"contentType": "html", "content": "<b>At noon</b>"},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "a@example.org"}, "type": "required"}}})
}

func (h *graphHarness) standup() []byte {
	return graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly())
}

// invitation is someone else's meeting the account is invited to, not yet answered (as the
// invitee's copy).
func (h *graphHarness) invitation(more map[string]any) []byte {
	return graphEvent("Review", "2026-03-04T13:00:00", "2026-03-04T14:00:00", with(map[string]any{
		"isOrganizer": false, "iCalUId": "uid-Review",
		"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org", "name": "Boss"}},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": h.account.Email}, "type": "required",
			"status": map[string]any{"response": "none"}}},
		"responseStatus": map[string]any{"response": "notResponded"},
		"isReminderOn":   true, "reminderMinutesBeforeStart": 15,
	}, more))
}

func newGraphEvent(title string) model.EventDetails {
	return model.EventDetails{Title: title, Start: stockholm(2026, 3, 5, 10), End: stockholm(2026, 3, 5, 11), Reminder: count(15)}
}

// started is a calendar with what the events are, synced once.
func (h *graphHarness) started(events ...[]byte) (*GraphSyncer, []string) {
	h.t.Helper()
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	var ids []string
	for _, e := range events {
		ids = append(ids, h.graph.PutEvent(e, home))
	}
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	return s, ids
}

func (h *graphHarness) rename(e model.CalendarEvent, title string) {
	h.t.Helper()
	d := e.Occurrence.Details
	d.Title = title
	h.must(h.store.UpdateEvent(h.ctx, e.ID, d, nil, model.EditScope{}))
}

func TestAGraphCreateReachesGraphAndIsHeld(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started()
	_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Plan"), nil, h.calendarID())
	h.must(err)
	h.must(s.Sync(h.ctx))
	all := h.graph.AllEventsJSON()
	if len(all) != 1 || object(t, all[0])["subject"] != "Plan" || h.pendingChanges() != 0 || !h.heldEvent("Plan").IsEditable {
		t.Fatalf("%d on Graph, %d pending", len(all), h.pendingChanges())
	}
	h.must(s.Sync(h.ctx))
	if len(h.graph.AllEventsJSON()) != 1 {
		t.Error("made twice")
	}
}

func TestALostGraphCreateIsFoundNotDuplicated(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started()
	_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Plan"), nil, h.calendarID())
	h.must(err)
	h.graph.DropAnswerOfNextPost()
	_ = s.Sync(h.ctx)
	h.must(s.Sync(h.ctx))
	if len(h.graph.AllEventsJSON()) != 1 || h.pendingChanges() != 0 {
		t.Errorf("%d on Graph, %d pending", len(h.graph.AllEventsJSON()), h.pendingChanges())
	}
}

func TestAGraphSeriesIsCreatedWithItsPattern(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started()
	_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Weekly"), rule(model.RecurrenceRule{Freq: model.Weekly, Count: count(3)}), h.calendarID())
	h.must(err)
	h.must(s.Sync(h.ctx))
	made := object(t, h.graph.AllEventsJSON()[0])
	recurrence, _ := made["recurrence"].(map[string]any)
	rng, _ := recurrence["range"].(map[string]any)
	if rng["type"] != "numbered" || len(h.titled("Weekly")) != 3 {
		t.Errorf("range %v, %d held", rng, len(h.titled("Weekly")))
	}
}

func TestAGraphUpdateOfTheTitleSendsOnlyTheTitle(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Dinner")
	h.must(s.Sync(h.ctx))
	patch := h.last(http.MethodPatch)
	if patch.Header.Get("If-Match") != `W/"ck1"` || !reflect.DeepEqual(bodyKeys(object(t, patch.Body)), []string{"subject"}) {
		t.Errorf("patch %s %s", patch.Header.Get("If-Match"), patch.Body)
	}
	if h.serverEvent(ids[0])["subject"] != "Dinner" || h.pendingChanges() != 0 {
		t.Error("not sent")
	}
}

func TestAGraphUpdateConflictKeepsBoth(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	h.graph.EditEvent(ids[0], "subject", "Theirs")
	h.must(s.Sync(h.ctx))
	if h.heldEvent("Theirs").Conflict == nil || h.serverEvent(ids[0])["subject"] != "Theirs" {
		t.Error("no conflict")
	}
}

func TestAGraphUpdateOfAGoneEventFails(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	h.graph.RemoveEvent(ids[0])
	_ = s.Sync(h.ctx)
	if !h.heldEvent("Mine").ChangeFailed {
		t.Error("not failed")
	}
}

func TestAGraphDeleteReachesGraphAndAGoneOneIsDone(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch(), graphEvent("Tea", "2026-03-05T15:00:00", "2026-03-05T15:30:00", nil))
	h.must(h.store.DeleteEvent(h.ctx, h.heldEvent("Lunch").ID, model.EditScope{}))
	h.must(h.store.DeleteEvent(h.ctx, h.heldEvent("Tea").ID, model.EditScope{}))
	h.graph.RemoveEvent(ids[1])
	h.must(s.Sync(h.ctx))
	if _, ok := h.graph.EventJSON(ids[0]); ok || h.pendingChanges() != 0 || len(h.held()) != 0 {
		t.Errorf("%d pending, %d held", h.pendingChanges(), len(h.held()))
	}
}

func TestThisOccurrenceIsPatchedOnGraphByItsInstanceID(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	d := second.Occurrence.Details
	d.Title = "Standup, special"
	h.must(h.store.UpdateEvent(h.ctx, second.ID, d, nil, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
	h.must(s.Sync(h.ctx))
	if p := h.last(http.MethodPatch); !strings.HasPrefix(p.Path, "/v1.0/me/events/occ."+ids[0]+".2026-03-09") {
		t.Errorf("patched %s", p.Path)
	}
	if len(h.held()) != 4 || len(h.titled("Standup, special")) != 1 || h.pendingChanges() != 0 {
		t.Errorf("held %v", h.held())
	}
}

func TestDeletingThisOccurrenceDeletesTheGraphInstance(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	h.must(h.store.DeleteEvent(h.ctx, second.ID, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
	h.must(s.Sync(h.ctx))
	if got := h.serverEvent(ids[0])["cancelledOccurrences"]; !reflect.DeepEqual(got, []any{"OID." + ids[0] + ".2026-03-09"}) {
		t.Errorf("cancelled %v", got)
	}
	if len(h.held()) != 3 {
		t.Errorf("%d held", len(h.held()))
	}
}

// Offline, one occurrence deleted and then the series renamed: both reach Graph, no conflict.
func TestAGraphOccurrenceEditThenASeriesEditIsNoConflict(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	h.must(h.store.DeleteEvent(h.ctx, second.ID, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
	first := h.heldEvent("Standup")
	series, _, err := h.store.Series(h.ctx, first.ID)
	h.must(err)
	d := first.Occurrence.Details
	d.Title = "Daily"
	h.must(h.store.UpdateEvent(h.ctx, first.ID, d, series.Rule, model.EditScope{}))
	// Exchange gives the series event a new version when one of its occurrences changes.
	h.graph.EditEvent(ids[0], "importance", "normal")
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["subject"] != "Daily" || h.heldEvent("Daily").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("subject %v", h.serverEvent(ids[0])["subject"])
	}
}

// An occurrence already deleted elsewhere: the owner's delete of it is done, not failed.
func TestDeletingAGraphOccurrenceAlreadyGoneIsDone(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	h.must(h.store.DeleteEvent(h.ctx, second.ID, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
	h.graph.CancelOccurrence(ids[0], "2026-03-09")
	h.must(s.Sync(h.ctx))
	if h.pendingChanges() != 0 || h.heldEvent("Standup").ChangeFailed || len(h.held()) != 3 {
		t.Errorf("%d pending, %d held", h.pendingChanges(), len(h.held()))
	}
}

// An all-day series' occurrence is found by its date, wherever the phone is: west of UTC, and
// fourteen hours east of it.
func TestAnAllDayGraphOccurrenceIsFoundFromAnotherZone(t *testing.T) {
	for _, zone := range []string{"America/Los_Angeles", "Pacific/Kiritimati"} {
		t.Run(zone, func(t *testing.T) {
			h := withGraphCalendar(t)
			home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
			series := h.graph.PutEvent(graphEvent("Holiday", "2026-03-02T00:00:00", "2026-03-03T00:00:00", with(graphWeekly(), map[string]any{"isAllDay": true})), home)
			s := h.syncerIn(h.account, mustZone(zone))
			h.must(s.Sync(h.ctx))
			all, err := h.store.Occurrences(h.ctx, graphNow.AddDate(0, 0, -30), graphNow.AddDate(0, 0, 60), nil)
			h.must(err)
			var second *model.CalendarEvent
			for i, o := range all {
				if r := o.Occurrence.RecurrenceID; r != nil && *r == model.DateOnly(2026, 3, 9) {
					second = &all[i]
				}
			}
			if second == nil {
				t.Fatalf("no occurrence on the 9th in %d", len(all))
			}
			h.must(h.store.DeleteEvent(h.ctx, second.ID, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
			h.must(s.Sync(h.ctx))
			if got := h.serverEvent(series)["cancelledOccurrences"]; !reflect.DeepEqual(got, []any{"OID." + series + ".2026-03-09"}) {
				t.Errorf("cancelled %v", got)
			}
		})
	}
}

func TestAGraphRefusalForGoodFails(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	h.graph.FailNext(400)
	_ = s.Sync(h.ctx)
	if !h.heldEvent("Mine").ChangeFailed {
		t.Error("not failed")
	}
}

func TestGraphServerTroubleCountsAttempts(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	for i := range serverAttempts {
		if h.heldEvent("Mine").ChangeFailed {
			t.Fatalf("failed after %d tries", i)
		}
		h.graph.FailNext(500)
		_ = s.RunChanges(h.ctx)
	}
	if !h.heldEvent("Mine").ChangeFailed {
		t.Error("not failed")
	}
}

// Graph's trouble with a change does not keep the calendars from coming in.
func TestGraphServerTroubleWithAChangeStillBringsTheCalendarsIn(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Mine")
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	h.graph.PutEvent(graphEvent("Tea", "2026-03-05T15:00:00", "2026-03-05T15:30:00", nil), graphCalendarOf(cals[0]).ID)
	h.graph.FailNext(500)
	if err := s.Sync(h.ctx); err == nil {
		t.Error("the trouble went unsaid")
	}
	if len(h.titled("Tea")) != 1 {
		t.Errorf("held %v", h.held())
	}
}

// An occurrence changed and then the series renamed: the rename goes over the series' new
// version, no conflict.
func TestAGraphOccurrenceUpdateThenASeriesEditIsNoConflict(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	d := second.Occurrence.Details
	d.Title = "Standup, special"
	h.must(h.store.UpdateEvent(h.ctx, second.ID, d, nil, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
	first := h.heldEvent("Standup")
	series, _, err := h.store.Series(h.ctx, first.ID)
	h.must(err)
	renamed := first.Occurrence.Details
	renamed.Title = "Daily"
	h.must(h.store.UpdateEvent(h.ctx, first.ID, renamed, series.Rule, model.EditScope{}))
	h.graph.EditEvent(ids[0], "importance", "normal")
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["subject"] != "Daily" || h.heldEvent("Daily").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("subject %v", h.serverEvent(ids[0])["subject"])
	}
}

func TestADeleteOfAnUnsentGraphCreateIsDroppedWithoutARequest(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started()
	id, err := h.store.CreateEvent(h.ctx, newGraphEvent("Never"), nil, h.calendarID())
	h.must(err)
	h.must(h.store.DeleteEvent(h.ctx, id, model.EditScope{}))
	before := len(h.graph.Requests())
	h.must(s.RunChanges(h.ctx))
	if len(h.graph.Requests()) != before || h.pendingChanges() != 0 {
		t.Errorf("%d requests, %d pending", len(h.graph.Requests())-before, h.pendingChanges())
	}
}

func TestAnAnswerGoesToGraphWhichAnswersTheOrganiser(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.invitation(nil))
	h.must(h.store.Respond(h.ctx, h.heldEvent("Review").ID, model.ResponseAccepted, model.EditScope{}, true, ""))
	h.must(s.Sync(h.ctx))
	post := h.last(http.MethodPost)
	if !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[0]+"/accept") || object(t, post.Body)["sendResponse"] != true {
		t.Errorf("post %s %s", post.Path, post.Body)
	}
	own, _ := model.OwnAttendee(h.heldEvent("Review").Occurrence.Details, []string{h.account.Email})
	if h.pendingChanges() != 0 || own.Response != model.ResponseAccepted {
		t.Errorf("%d pending, own %+v", h.pendingChanges(), own)
	}
	// Graph answers the organiser itself: the app writes no reply of its own.
	if n, err := h.store.PendingCount(h.ctx, h.account.ID); err != nil || n != 0 {
		t.Errorf("%d mail actions", n)
	}
}

func TestAnAnswersCommentGoesToGraph(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.invitation(nil))
	h.must(h.store.Respond(h.ctx, h.heldEvent("Review").ID, model.ResponseTentative, model.EditScope{}, true, "Maybe\nlate"))
	h.must(s.Sync(h.ctx))
	comment, _ := object(t, h.last(http.MethodPost).Body)["comment"].(string)
	if !strings.Contains(comment, "Maybe") || !strings.Contains(comment, "late") || strings.Contains(comment, "\n") {
		t.Errorf("comment %q", comment)
	}
}

func TestADeclineWithoutAReplyTellsGraphNotToSendOne(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.invitation(nil))
	id := h.heldEvent("Review").ID
	h.must(h.store.Respond(h.ctx, id, model.ResponseDeclined, model.EditScope{}, false, ""))
	h.must(s.Sync(h.ctx))
	post := h.last(http.MethodPost)
	if !strings.HasPrefix(post.Path, "/v1.0/me/events/"+ids[0]+"/decline") || object(t, post.Body)["sendResponse"] != false || h.pendingChanges() != 0 {
		t.Errorf("post %s %s", post.Path, post.Body)
	}
	// Graph took the declined meeting out of the calendar: it goes here too, not as a failure.
	h.must(s.Sync(h.ctx))
	if _, ok, err := h.store.Series(h.ctx, id); err != nil || ok {
		t.Error("still held")
	}
}

func TestAGraphOccurrenceIsAnsweredByItsInstanceID(t *testing.T) {
	h := withGraphCalendar(t)
	weekly := with(graphWeekly(), map[string]any{"isOrganizer": false,
		"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"}},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": h.account.Email}, "type": "required"}}})
	s, ids := h.started(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", weekly))
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	h.must(h.store.Respond(h.ctx, second.ID, model.ResponseTentative, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}, true, ""))
	h.must(s.Sync(h.ctx))
	if p := h.last(http.MethodPost); !strings.HasPrefix(p.Path, "/v1.0/me/events/occ."+ids[0]+".2026-03-09/tentativelyAccept") || h.pendingChanges() != 0 {
		t.Errorf("post %s", p.Path)
	}
}

func TestTheOwnReminderOfAGraphInvitationIsPatched(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.invitation(nil))
	h.must(h.store.SetOwnReminder(h.ctx, h.heldEvent("Review").ID, count(30), model.EditScope{}))
	h.must(s.Sync(h.ctx))
	patch := object(t, h.last(http.MethodPatch).Body)
	if patch["reminderMinutesBeforeStart"] != float64(30) || patch["isReminderOn"] != true {
		t.Errorf("patch %v", patch)
	}
	if r := h.heldEvent("Review").Occurrence.Details.Reminder; r == nil || *r != 30 {
		t.Errorf("reminder %v", r)
	}
	h.must(h.store.SetOwnReminder(h.ctx, h.heldEvent("Review").ID, nil, model.EditScope{}))
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["isReminderOn"] != false || h.heldEvent("Review").Occurrence.Details.Reminder != nil || h.pendingChanges() != 0 {
		t.Error("the reminder stayed")
	}
}

// The meeting gone before the decline reached Graph: the decline is done, not failed.
func TestADeclineOfAMeetingAlreadyGoneFromGraphIsDone(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.invitation(nil))
	id := h.heldEvent("Review").ID
	h.must(h.store.Respond(h.ctx, id, model.ResponseDeclined, model.EditScope{}, true, ""))
	h.graph.RemoveEvent(ids[0])
	h.must(s.Sync(h.ctx))
	if _, ok, err := h.store.Series(h.ctx, id); err != nil || ok {
		t.Error("still held")
	}
}

// An answer Graph has no action for (delegated) is not dropped without a word: it fails, and
// nothing is sent.
func TestAnAnswerGraphCannotSendFails(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.invitation(nil))
	h.must(h.store.Respond(h.ctx, h.heldEvent("Review").ID, model.ResponseDelegated, model.EditScope{}, true, ""))
	_ = s.Sync(h.ctx)
	if len(h.requestsOf(http.MethodPost)) != 0 || !h.heldEvent("Review").ChangeFailed {
		t.Error("sent, or not failed")
	}
}

// The organiser asked for no response: the answer is given without one, as Graph requires.
func TestAnAnswerToAMeetingThatWantsNoResponseSendsNone(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started(h.invitation(map[string]any{"responseRequested": false}))
	h.must(h.store.Respond(h.ctx, h.heldEvent("Review").ID, model.ResponseAccepted, model.EditScope{}, true, ""))
	h.must(s.Sync(h.ctx))
	if object(t, h.last(http.MethodPost).Body)["sendResponse"] != false || h.pendingChanges() != 0 || h.heldEvent("Review").ChangeFailed {
		t.Error("a response was asked for")
	}
}

// An answer gives Graph's event a new version: an edit of the whole event sent after it in the
// same change matches that version, not the one held before, and is no conflict. (The store never
// queues both on one event, so the syncer is given them directly.)
func TestAnEditAfterAnAnswerMatchesGraphsNewVersion(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	client, ok, err := s.client(h.ctx)
	if err != nil || !ok {
		t.Fatalf("client: %v %v", ok, err)
	}
	held, ok, err := client.Event(h.ctx, ids[0])
	if err != nil || !ok {
		t.Fatalf("event: %v %v", ok, err)
	}
	target := s.targetOf(held)
	target.id = ids[0]
	local, _, err := h.store.Series(h.ctx, h.heldEvent("Lunch").ID)
	h.must(err)
	h.must(s.apply(h.ctx, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseAccepted}, &target, local, client))
	d := *local.Base
	d.Title = "Dinner"
	h.must(s.apply(h.ctx, model.EventEdit{Kind: model.EditUpdate, Details: &d}, &target, local, client))
	if h.serverEvent(ids[0])["subject"] != "Dinner" {
		t.Errorf("subject %v", h.serverEvent(ids[0])["subject"])
	}
}

// change edits the held event's details as the owner does.
func (h *graphHarness) change(e model.CalendarEvent, edit func(*model.EventDetails)) {
	h.t.Helper()
	d := e.Occurrence.Details
	edit(&d)
	h.must(h.store.UpdateEvent(h.ctx, e.ID, d, nil, model.EditScope{}))
}

// startOn is the server event's start as Graph writes it.
func (h *graphHarness) startOn(id string) string {
	h.t.Helper()
	start, _ := h.serverEvent(id)["start"].(map[string]any)
	text, _ := start["dateTime"].(string)
	return text
}

// guestResponse is the answer Graph holds for the guest at address.
func (h *graphHarness) guestResponse(id, address string) string {
	h.t.Helper()
	attendees, _ := h.serverEvent(id)["attendees"].([]any)
	for _, a := range attendees {
		attendee, _ := a.(map[string]any)
		email, _ := attendee["emailAddress"].(map[string]any)
		if email["address"] == address {
			status, _ := attendee["status"].(map[string]any)
			text, _ := status["response"].(string)
			return text
		}
	}
	return ""
}

func movedToThree(d *model.EventDetails) {
	d.Start, d.End = stockholm(2026, 3, 4, 15), stockholm(2026, 3, 4, 16)
}

// Exchange gives a new event a new change key on its own soon after it is made: a change the
// owner makes then is no conflict.
func TestAGraphChangeSoonAfterTheCreateGoesThrough(t *testing.T) {
	h := withGraphCalendar(t)
	s, _ := h.started()
	_, err := h.store.CreateEvent(h.ctx, newGraphEvent("Plan"), nil, h.calendarID())
	h.must(err)
	h.must(s.Sync(h.ctx))
	made, _ := object(t, h.graph.AllEventsJSON()[0])["id"].(string)
	h.graph.TouchEvent(made)
	h.change(h.heldEvent("Plan"), func(d *model.EventDetails) {
		d.Title = "Plan B"
		movedToThree(d)
	})
	h.must(s.Sync(h.ctx))
	if h.serverEvent(made)["subject"] != "Plan B" || !strings.HasPrefix(h.startOn(made), "2026-03-04T15:00") {
		t.Errorf("server has %v at %s", h.serverEvent(made)["subject"], h.startOn(made))
	}
	if h.heldEvent("Plan B").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, %d pending", h.heldEvent("Plan B").Conflict, h.pendingChanges())
	}
}

// A guest's answer moves the change key of the organiser's meeting: the organiser's new time
// goes through, and the guest's answer stays.
func TestAnOrganisersChangeAfterAGuestAnsweredGoesThrough(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.graph.AnswerAsGuest(ids[0], "a@example.org", "accepted")
	h.change(h.heldEvent("Lunch"), movedToThree)
	h.must(s.Sync(h.ctx))
	if !strings.HasPrefix(h.startOn(ids[0]), "2026-03-04T15:00") || h.heldEvent("Lunch").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("start %s, conflict %v, %d pending", h.startOn(ids[0]), h.heldEvent("Lunch").Conflict, h.pendingChanges())
	}
	if got := h.guestResponse(ids[0], "a@example.org"); got != "accepted" {
		t.Errorf("guest's answer %q", got)
	}
}

// The server changed what the owner changed, to something else: that is still a conflict.
func TestAGraphChangeOfTheSameFieldIsStillAConflict(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.graph.AnswerAsGuest(ids[0], "a@example.org", "accepted")
	h.change(h.heldEvent("Lunch"), func(d *model.EventDetails) {
		d.Title = "Mine"
		movedToThree(d)
	})
	h.graph.EditEvent(ids[0], "subject", "Theirs")
	h.must(s.Sync(h.ctx))
	if h.heldEvent("Theirs").Conflict == nil || h.serverEvent(ids[0])["subject"] != "Theirs" || strings.HasPrefix(h.startOn(ids[0]), "2026-03-04T15:00") {
		t.Errorf("no conflict: server has %v at %s", h.serverEvent(ids[0])["subject"], h.startOn(ids[0]))
	}
}

// Keeping the owner's version of a meeting a guest answered meanwhile sends it over the server's
// current version: the conflict clears, and the guest's answer stays.
func TestKeepingMineOverAGraphMeetingAGuestAnsweredClearsTheConflict(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.change(h.heldEvent("Lunch"), func(d *model.EventDetails) {
		d.Title = "Mine"
		movedToThree(d)
	})
	h.graph.EditEvent(ids[0], "subject", "Theirs")
	h.must(s.Sync(h.ctx))
	conflicted := h.heldEvent("Theirs")
	if conflicted.Conflict == nil {
		t.Fatal("no conflict to resolve")
	}
	h.graph.AnswerAsGuest(ids[0], "a@example.org", "accepted")
	h.must(h.store.ApplyEventConflictAgain(h.ctx, conflicted.ID))
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["subject"] != "Mine" || !strings.HasPrefix(h.startOn(ids[0]), "2026-03-04T15:00") {
		t.Errorf("server has %v at %s", h.serverEvent(ids[0])["subject"], h.startOn(ids[0]))
	}
	if got := h.guestResponse(ids[0], "a@example.org"); got != "accepted" {
		t.Errorf("guest's answer %q", got)
	}
	if h.heldEvent("Mine").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, %d pending", h.heldEvent("Mine").Conflict, h.pendingChanges())
	}
}

// The server changed another field than the owner did: both survive, no conflict.
func TestAGraphChangeOfAnotherFieldKeepsBoth(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.rename(h.heldEvent("Lunch"), "Dinner")
	h.graph.EditEvent(ids[0], "location", map[string]any{"displayName": "Room 4"})
	h.must(s.Sync(h.ctx))
	place, _ := h.serverEvent(ids[0])["location"].(map[string]any)
	if h.serverEvent(ids[0])["subject"] != "Dinner" || place["displayName"] != "Room 4" {
		t.Errorf("server has %v in %v", h.serverEvent(ids[0])["subject"], place)
	}
	if held := h.heldEvent("Dinner"); held.Conflict != nil || held.Occurrence.Details.Place != "Room 4" || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, place %q, %d pending", held.Conflict, held.Occurrence.Details.Place, h.pendingChanges())
	}
}

// Notes the owner's editor only trimmed are not the owner's change: the server's new notes stay.
func TestTrimmedNotesDoNotOverwriteTheServersNewNotes(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", map[string]any{
		"body": map[string]any{"contentType": "text", "content": "Agenda\n"}}))
	h.change(h.heldEvent("Lunch"), func(d *model.EventDetails) {
		d.Title = "Dinner"
		d.Notes = "Agenda"
	})
	h.graph.EditEvent(ids[0], "body", map[string]any{"contentType": "text", "content": "New agenda"})
	h.must(s.Sync(h.ctx))
	body, _ := h.serverEvent(ids[0])["body"].(map[string]any)
	if h.serverEvent(ids[0])["subject"] != "Dinner" || body["content"] != "New agenda" {
		t.Errorf("server has %v with %v", h.serverEvent(ids[0])["subject"], body)
	}
	if h.heldEvent("Dinner").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, %d pending", h.heldEvent("Dinner").Conflict, h.pendingChanges())
	}
}

// The conflict is stored while the server already holds the guest's answer, and the owner's copy
// still has none: keeping mine clears it, and the guest's answer stays.
func TestKeepingMineWhenTheConflictAlreadyHeldTheGuestsAnswer(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.lunch())
	h.change(h.heldEvent("Lunch"), func(d *model.EventDetails) { d.Title = "Mine" })
	h.graph.AnswerAsGuest(ids[0], "a@example.org", "accepted")
	h.graph.EditEvent(ids[0], "subject", "Theirs")
	h.must(s.Sync(h.ctx))
	conflicted := h.heldEvent("Theirs")
	if conflicted.Conflict == nil {
		t.Fatal("no conflict to resolve")
	}
	h.must(h.store.ApplyEventConflictAgain(h.ctx, conflicted.ID))
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["subject"] != "Mine" {
		t.Errorf("server has %v", h.serverEvent(ids[0])["subject"])
	}
	if got := h.guestResponse(ids[0], "a@example.org"); got != "accepted" {
		t.Errorf("guest's answer %q", got)
	}
	if h.heldEvent("Mine").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, %d pending", h.heldEvent("Mine").Conflict, h.pendingChanges())
	}
}

// seriesThenOccurrence renames the standup series and then retitles its second occurrence, as one
// change.
func (h *graphHarness) seriesThenOccurrence() {
	h.t.Helper()
	first := h.heldEvent("Standup")
	series, _, err := h.store.Series(h.ctx, first.ID)
	h.must(err)
	d := first.Occurrence.Details
	d.Title = "Daily"
	h.must(h.store.UpdateEvent(h.ctx, first.ID, d, series.Rule, model.EditScope{}))
	second := h.occurrenceOn("2026-03-09T00:00:00Z")
	o := second.Occurrence.Details
	o.Title = "Daily, special"
	h.must(h.store.UpdateEvent(h.ctx, second.ID, o, nil, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
}

// The series' change key moved with nothing changed in its occurrences or rule: the owner's edit
// of one occurrence goes through with the series'.
func TestAGraphOccurrenceEditAfterTheChangeKeyMovedGoesThrough(t *testing.T) {
	h := withGraphCalendar(t)
	s, ids := h.started(h.standup())
	h.seriesThenOccurrence()
	h.graph.TouchEvent(ids[0])
	h.must(s.Sync(h.ctx))
	if h.serverEvent(ids[0])["subject"] != "Daily" || len(h.titled("Daily, special")) != 1 {
		t.Errorf("server has %v, held %v", h.serverEvent(ids[0])["subject"], h.held())
	}
	if h.heldEvent("Daily").Conflict != nil || h.pendingChanges() != 0 {
		t.Errorf("conflict %v, %d pending", h.heldEvent("Daily").Conflict, h.pendingChanges())
	}
}

// The server changed the series' occurrences or its rule under the owner's edit of one: still a
// conflict.
func TestAGraphOccurrenceEditOverChangedOccurrencesIsAConflict(t *testing.T) {
	changes := map[string]func(*graphserver.Server, string){
		"occurrences": func(g *graphserver.Server, id string) {
			g.AddException(id, graphUTC("2026-03-09T08:00:00Z"), gJSON(map[string]any{"subject": "Standup, moved"}))
			// Exchange gives the series a new version when one of its occurrences changes.
			g.TouchEvent(id)
		},
		"rule": func(g *graphserver.Server, id string) {
			g.EditEvent(id, "recurrence", map[string]any{
				"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"},
				"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 3},
			})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			h := withGraphCalendar(t)
			s, ids := h.started(h.standup())
			h.seriesThenOccurrence()
			change(h.graph, ids[0])
			h.must(s.Sync(h.ctx))
			if h.serverEvent(ids[0])["subject"] != "Standup" || h.heldEvent("Standup").Conflict == nil {
				t.Errorf("no conflict: server has %v, held %v", h.serverEvent(ids[0])["subject"], h.held())
			}
		})
	}
}
