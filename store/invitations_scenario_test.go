// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Invitations and meetings as the owner answers and runs them: an invitation inserted and answered,
// the server's copy taking the app's place, replies owed once, a series answered by occurrence,
// guests' answers and proposals taken, reminders handed.
func TestInvitationsInUse(t *testing.T) {
	f := newInviteFixture(t, false)

	if !t.Run("an invitation is inserted tentative, answered, declined and brought back", func(t *testing.T) {
		id := f.insert(single("inv-1", invitation()))
		shown := f.titled("Planning")
		if shown.ID != id || !shown.IsTentative || !shown.IsInvitation || shown.IsEditable || shown.Origin != model.OriginApp {
			t.Fatalf("shown %+v", shown)
		}
		if q := f.mustPending(id); len(q.Edits) != 1 || q.Edits[0].Kind != model.EditCreate || q.Href != "" {
			t.Fatalf("queued %+v", q)
		}
		href, ics, ok, _ := f.s.EventCreateTarget(ctx, id)
		if !ok || string(ics) != "INVITE inv-1" || !strings.HasPrefix(href, workHref) {
			t.Fatalf("target %q %q", href, ics)
		}
		if again := f.insert(single("inv-1", invitation())); again != id {
			t.Fatal("the same UID is another event")
		}
		f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, " Gladly\r\nsee you\x00 "))
		f.must(f.s.Respond(ctx, id, model.ResponseTentative, wholeEvent, false, ""))
		edits := f.mustPending(id).Edits
		if len(edits) != 3 || edits[1].Kind != model.EditRespond || edits[1].Comment != "Gladly  see you" {
			t.Fatalf("queued %+v", edits)
		}
		if !f.titled("Planning").IsTentative {
			t.Fatal("not tentative")
		}
		f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
		if slices.Contains(titles(f.all()), "Planning") {
			t.Fatal("a declined event is still shown")
		}
		kept, ok, _ := f.s.EventByUID(ctx, f.account.ID, "inv-1", nil)
		if !ok || kept.ID != id || *kept.OwnResponse != model.ResponseDeclined {
			t.Fatalf("kept %+v", kept)
		}
		f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
		if !slices.Contains(titles(f.all()), "Planning") {
			t.Fatal("accepting after all does not bring it back")
		}
		expectError(t, f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent), ErrReadOnly)
	}) {
		return
	}

	if !t.Run("the server's copy replaces the app's and carries its answer, and a series is answered by occurrence", func(t *testing.T) {
		app := f.insert(single("inv-2", invited(ev{title: "Review", day: 11}, model.ResponseNeedsAction)))
		created := f.mustPending(app)
		f.must(f.s.EventChangeDone(ctx, app, EventDone{Revision: created.Revision, Href: workHref + "app.ics", ETag: "a1",
			ICS: []byte("INVITE"), Series: single("inv-2", invited(ev{title: "Review", day: 11}, model.ResponseNeedsAction))}))
		f.must(f.s.Respond(ctx, app, model.ResponseAccepted, wholeEvent, true, ""))
		f.must(f.s.SetOwnReminder(ctx, app, ptr(30), wholeEvent))
		f.remote(workHref+"server.ics", single("inv-2", invited(ev{title: "Review", day: 11}, model.ResponseNeedsAction)), "")
		server := f.titled("Review")
		if server.ID == app || server.Origin != model.OriginServer || *server.OwnResponse != model.ResponseAccepted || *server.Occurrence.Details.Reminder != 30 {
			t.Fatalf("server %+v", server)
		}
		if gone := f.mustPending(app); len(gone.Edits) != 1 || !isEventDelete(gone.Edits[0]) || gone.Href != workHref+"app.ics" {
			t.Fatalf("app copy %+v", gone)
		}
		got := f.mustPending(server.ID).Edits
		if len(got) != 2 || !reflect.DeepEqual(got[0], respond(model.ResponseAccepted, wholeEvent, true)) || got[1].Kind != model.EditOwnReminder {
			t.Fatalf("carried %+v", got)
		}
		f.remote(workHref+"series.ics", recurring("inv-3", invited(ev{title: "Series", day: 10}, model.ResponseNeedsAction)), "")
		series := f.titled("Series").ID
		f.must(f.s.Respond(ctx, series, model.ResponseAccepted, occurrenceOf(utc(2026, 12, 17, 9)), true, ""))
		var answered []model.Response
		for _, e := range f.all() {
			if e.Occurrence.Details.Title == "Series" {
				answered = append(answered, *e.OwnResponse)
			}
		}
		n, a := model.ResponseNeedsAction, model.ResponseAccepted
		if !slices.Equal(answered, []model.Response{n, a, n, n}) {
			t.Fatalf("answers %v", answered)
		}
		f.must(f.s.Respond(ctx, series, model.ResponseAccepted, wholeEvent, true, ""))
		f.must(f.s.Respond(ctx, series, model.ResponseDeclined, occurrenceOf(utc(2026, 12, 24, 9)), true, ""))
		if got := responses(f.occurrencesOf("Series")); !slices.Equal(got, []model.Response{a, a, a}) {
			t.Fatalf("a series declined once shows %v", got)
		}
	}) {
		return
	}

	if !t.Run("a done answer queues its reply once, a failed reply is retried or cleared", func(t *testing.T) {
		f.remote(workHref+"r.ics", single("u-r", invited(ev{title: "Reply", day: 14}, model.ResponseNeedsAction)), "")
		id := f.titled("Reply").ID
		f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
		first := f.mustPending(id)
		f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
		second := f.mustPending(id)
		done := single("u-r", invited(ev{title: "Reply", day: 14}, model.ResponseAccepted))
		before := len(f.draftsHeld())
		f.respondDone(id, first.Revision, "e2", done, f.reply("<reply@example.org>", "Accepted: Reply"), "")
		f.respondDone(id, first.Revision, "e2", done, f.reply("<reply@example.org>", "Accepted: Reply"), "")
		if got := len(f.draftsHeld()); got != before+1 {
			t.Fatalf("%d replies for one answer", got-before)
		}
		f.respondDone(id, second.Revision, "e3", single("u-r", invited(ev{title: "Reply", day: 14}, model.ResponseDeclined)),
			f.reply("<reply-2@example.org>", "Declined: Reply"), "")
		if got := len(f.draftsHeld()); got != before+2 {
			t.Fatalf("%d replies for two answers", got-before)
		}
		if _, ok := f.pendingOf(id); ok {
			t.Fatal("still queued")
		}
		// A reply that cannot be filed (no Drafts folder) is a failed reply, retried once there is one.
		f := newInviteFixture(t, false)
		f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
		f.remote(workHref+"r2.ics", single("u-r2", invited(ev{title: "Failing", day: 15}, model.ResponseNeedsAction)), "")
		fid := f.titled("Failing").ID
		f.must(f.s.Respond(ctx, fid, model.ResponseAccepted, wholeEvent, true, ""))
		accepted := single("u-r2", invited(ev{title: "Failing", day: 15}, model.ResponseAccepted))
		f.respondDone(fid, f.mustPending(fid).Revision, "e2", accepted, f.reply("<r@example.org>", "Accepted"), "")
		if e := f.titled("Failing"); !e.ChangeFailed || !e.ReplyFailed {
			t.Fatalf("the reply did not fail: %+v", e)
		}
		expectError(t, f.s.RetryEventReply(ctx, fid), ErrNoSuchFolder)
		folders := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "Drafts", Name: "Drafts", Kind: model.FolderDrafts, UIDValidity: 1})
		f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
		f.must(f.s.RetryEventReply(ctx, fid))
		if got := f.mustPending(fid).Edits; !reflect.DeepEqual(got, []model.EventEdit{respond(model.ResponseAccepted, wholeEvent, true)}) {
			t.Fatalf("queued %+v", got)
		}
	}) {
		return
	}

	if !t.Run("an organiser's change is held until the server catches up, and a guest's answer is taken only when it is theirs and not stale", func(t *testing.T) {
		f.remote(workHref+"m.ics", meetingOf("bo@example.org"), "")
		id := f.titled("Meeting").ID
		stamp := utc(2026, 12, 1, 9)
		take := func(a GuestAnswer) bool {
			t.Helper()
			ok, err := f.s.TakeGuestAnswer(ctx, id, a)
			f.must(err)
			return ok
		}
		if take(GuestAnswer{Guest: "cia@example.org", Response: model.ResponseAccepted, Stamp: stamp}) {
			t.Fatal("an answer from someone not invited was taken")
		}
		if !take(GuestAnswer{Guest: "Bo@Example.org", Response: model.ResponseAccepted, Stamp: stamp}) {
			t.Fatal("the guest's answer was not taken")
		}
		if take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseDeclined, Stamp: stamp.Add(-time.Hour)}) {
			t.Fatal("an earlier answer was taken")
		}
		if !take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseDeclined, Scope: occurrenceOf(utc(2026, 12, 17, 9))}) {
			t.Fatal("an occurrence's answer was not taken")
		}
		if ok, _ := f.s.TakeGuestAnswer(ctx, f.titled("Planning").ID, GuestAnswer{Guest: organiser, Response: model.ResponseAccepted}); ok {
			t.Fatal("an answer to someone else's meeting was taken")
		}
		// A proposal of a new time: from a guest of the owner's own meeting, the newer replaces the older.
		if f.take(id, Proposal{Guest: "cia@example.org", EventProposal: proposalAt(11, 9), Stamp: stamp}) {
			t.Fatal("a proposal from someone not invited was taken")
		}
		f.take(id, Proposal{Guest: "bo@example.org", EventProposal: proposalAt(11, 9), Stamp: stamp})
		if f.take(id, Proposal{Guest: "bo@example.org", EventProposal: proposalAt(12, 9), Stamp: stamp.Add(-time.Hour)}) {
			t.Fatal("an older proposal was taken")
		}
		if !f.take(id, Proposal{Guest: "bo@example.org", EventProposal: proposalAt(13, 9), Stamp: stamp.Add(time.Hour)}) {
			t.Fatal("a newer proposal was not taken")
		}
		if got := f.proposals(id); len(got) != 1 || got[0].Start != proposalAt(13, 9).Start {
			t.Fatalf("proposals %+v", got)
		}
	}) {
		return
	}

	t.Run("an invitation's state is recorded for its message, and reminders handed survive a reopen", func(t *testing.T) {
		id := f.titled("Planning").ID
		first, later := f.message(77), f.message(78)
		if _, ok := f.state(first); ok {
			t.Fatal("a state before one was recorded")
		}
		f.record(InvitationRecord{Message: first, Method: model.MethodRequest, UID: "inv-1", Event: id, Applied: true})
		if s, ok := f.state(first); !ok || s.Event == nil || s.Event.ID != id || !s.WasApplied || s.IsOutdated {
			t.Fatalf("state %+v", s)
		}
		f.record(InvitationRecord{Message: later, Method: model.MethodRequest, UID: "inv-1", Sequence: 1, Event: id, Applied: true})
		if s, _ := f.state(first); !s.IsOutdated {
			t.Fatal("an older invitation is not outdated")
		}
		if s, _ := f.state(later); s.IsOutdated || !s.IsUpdate {
			t.Fatalf("the update %+v", s)
		}
		handed := map[string]HandedReminder{
			"outwright.event.1.100": {Fire: 40, Title: "Lunch", Body: "12:00-13:00"},
			"outwright.event.2.200": {Fire: 140, Title: "Review", Body: "14:00-15:00"},
		}
		f.must(f.s.SetHandedReminders(ctx, handed))
		f.must(f.s.Close())
		f.s = open(f.t, f.path)
		got, err := f.s.HandedReminders(ctx)
		if err != nil || !maps.Equal(got, handed) {
			t.Fatalf("got %v %v", got, err)
		}
		f.must(f.s.SetHandedReminders(ctx, nil))
		if got, _ := f.s.HandedReminders(ctx); len(got) != 0 {
			t.Fatalf("after clearing: %v", got)
		}
	})
}

// occurrencesOf is the occurrences shown with the title.
func (f *calFixture) occurrencesOf(title string) []model.CalendarEvent {
	f.t.Helper()
	var out []model.CalendarEvent
	for _, e := range f.all() {
		if e.Occurrence.Details.Title == title {
			out = append(out, e)
		}
	}
	return out
}
