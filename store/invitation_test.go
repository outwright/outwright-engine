// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

const organiser = "boss@example.org"

// invited is an invitation from organiser to the account (anna@example.org), on the day given.
func invited(e ev, response model.Response) model.EventDetails {
	e.organizer = organiser
	e.attendees = []model.Attendee{{Email: organiser, Response: model.ResponseAccepted}, {Email: "anna@example.org", Response: response}}
	if e.title == "" {
		e.title = "Planning"
	}
	return e.details()
}

func invitation() model.EventDetails { return invited(ev{}, model.ResponseNeedsAction) }

const workHref = "https://dav.example.org/cal/work/"

// inviteFixture is a calendar fixture whose account has Drafts.
type inviteFixture struct {
	*calFixture
	drafts model.Folder
}

func newInviteFixture(t *testing.T, readOnly bool) *inviteFixture {
	t.Helper()
	f := newFixture(t)
	f.account.CalDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	folders := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "Drafts", Name: "Drafts", Kind: model.FolderDrafts, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: workHref, Name: "Work", IsReadOnly: readOnly}}))
	cals, err := f.s.Calendars(ctx, f.account.ID)
	f.must(err)
	return &inviteFixture{calFixture: &calFixture{fixture: f, cal: cals[0]}, drafts: f.folderOf(f.account.ID, model.FolderDrafts)}
}

func (f *inviteFixture) insert(series model.EventSeries) model.EventID {
	f.t.Helper()
	id, err := f.s.InsertInvitation(ctx, InvitationCopy{ICS: []byte("INVITE " + series.UID), Series: series, UID: series.UID, Calendar: f.cal.ID}, calWindow)
	f.must(err)
	return id
}

func (f *inviteFixture) pendingOf(id model.EventID) (PendingEventChange, bool) {
	f.t.Helper()
	for _, p := range f.pendingEvents() {
		if p.Event == id {
			return p, true
		}
	}
	return PendingEventChange{}, false
}

func (f *inviteFixture) mustPending(id model.EventID) PendingEventChange {
	f.t.Helper()
	p, ok := f.pendingOf(id)
	if !ok {
		f.t.Fatal("nothing queued")
	}
	return p
}

func (f *inviteFixture) message(uid uint32) model.MessageID {
	f.t.Helper()
	return f.upsert(f.inbox.ID, msg{uid: uid})[0]
}

func (f *inviteFixture) draftsHeld() []model.MessageRow {
	f.t.Helper()
	return f.list(ListQuery{Folder: f.drafts.ID})
}

func (f *inviteFixture) reply(header, subject string) *MeetingMail {
	return &MeetingMail{Row: model.MessageRow{Thread: model.ThreadID(header), From: model.Address{Email: "anna@example.org"},
		To: []model.Address{{Email: organiser}}, Subject: subject, Date: utc(2026, 12, 1, 0), IsRead: true, IsInvitation: true,
		InboxClass: model.InboxFocused, MessageIDHeader: header}, Body: []byte("Anna has accepted."), Text: "Anna has accepted."}
}

func (f *inviteFixture) respondDone(id model.EventID, revision int, etag string, series model.EventSeries, reply *MeetingMail, tag string) {
	f.t.Helper()
	f.must(f.s.RespondDone(ctx, id, RespondDone{EventDone: EventDone{Revision: revision, Href: workHref + "a.ics", ETag: etag,
		ICS: []byte("A"), Series: series, ScheduleTag: tag}, Reply: reply}))
}

func (f *inviteFixture) record(rec InvitationRecord) {
	f.t.Helper()
	f.must(f.s.RecordInvitation(ctx, rec))
}

func (f *inviteFixture) state(message model.MessageID) (model.InvitationState, bool) {
	f.t.Helper()
	s, ok, err := f.s.Invitation(ctx, message)
	f.must(err)
	return s, ok
}

func responses(events []model.CalendarEvent) []model.Response {
	var out []model.Response
	for _, e := range events {
		if e.OwnResponse == nil {
			out = append(out, -1)
		} else {
			out = append(out, *e.OwnResponse)
		}
	}
	return out
}

func respond(r model.Response, scope model.EditScope, sendReply bool) model.EventEdit {
	return model.EventEdit{Kind: model.EditRespond, Response: r, Scope: scope, SendReply: sendReply}
}

func TestWhetherTheServerSchedulesIsKeptPerAccount(t *testing.T) {
	f := newInviteFixture(t, false)
	if got, _ := f.s.ServerSchedules(ctx, f.account.ID); !got {
		t.Fatal("not taken as scheduling before it was asked")
	}
	for _, want := range []bool{false, true} {
		f.must(f.s.SetServerSchedules(ctx, f.account.ID, want))
		if got, _ := f.s.ServerSchedules(ctx, f.account.ID); got != want {
			t.Fatalf("schedules %v", got)
		}
	}
	f.must(f.s.SetServerSchedules(ctx, f.account.ID, false))
	other := f.addAccount("Bo", "bo@example.org", 1)
	if got, _ := f.s.ServerSchedules(ctx, other.ID); !got {
		t.Fatal("not taken as scheduling before it was asked")
	}
}

func TestOnlyACopyWhoseCreateHasNotLandedIsOffTheServer(t *testing.T) {
	f := newInviteFixture(t, false)
	inserted := f.insert(single("inv-1", invitation()))
	if on, _ := f.s.IsOnServer(ctx, inserted); on {
		t.Fatal("the app's copy is on the server")
	}
	f.remote("/cal/inv-2.ics", single("inv-2", invitation()), "")
	for _, e := range f.all() {
		if e.ID != inserted {
			if on, _ := f.s.IsOnServer(ctx, e.ID); !on {
				t.Fatal("the server's copy is off it")
			}
		}
	}
}

// TestASubscriptionsCopyIsNotTheInvitationsEvent: the same meeting in a subscribed calendar is not
// the event an invitation is about; the invitation goes into the account's own calendar.
func TestASubscriptionsCopyIsNotTheInvitationsEvent(t *testing.T) {
	f := newInviteFixture(t, false)
	published, err := f.s.AddSubscription(ctx, "k1", "example.org", "Work (published)", nil)
	f.must(err)
	f.remoteIn(published, "uid:inv-2", single("inv-2", invitation()), "x", calWindow)
	if _, ok, _ := f.s.InvitationEvent(ctx, f.account.ID, "inv-2"); ok {
		t.Fatal("the subscription's copy is the invitation's event")
	}
	id := f.insert(single("inv-2", invitation()))
	own, ok, _ := f.s.Event(ctx, id, nil)
	if !ok || own.CalendarID != f.cal.ID || !own.IsInvitation {
		t.Fatalf("own %+v", own)
	}
}

func TestAnInsertedInvitationIsQueuedAndTentative(t *testing.T) {
	f := newInviteFixture(t, false)
	id := f.insert(single("inv-1", invitation()))
	shown := f.theEvent()
	if shown.ID != id || !shown.IsTentative || !shown.IsInvitation || shown.IsEditable || shown.Origin != model.OriginApp {
		t.Fatalf("shown %+v", shown)
	}
	q := f.mustPending(id)
	if len(q.Edits) != 1 || q.Edits[0].Kind != model.EditCreate || q.Href != "" {
		t.Fatalf("queued %+v", q)
	}
	href, ics, ok, _ := f.s.EventCreateTarget(ctx, id)
	if !ok || string(ics) != "INVITE inv-1" || !strings.HasPrefix(href, workHref) || !strings.HasSuffix(href, ".ics") {
		t.Fatalf("target %q %q", href, ics)
	}
	if again := f.insert(single("inv-1", invitation())); again != id || len(f.all()) != 1 {
		t.Fatal("the same UID is another event")
	}
}

func TestAnAnswerIsQueuedAndChangesTentative(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	if s := f.theEvent(); s.IsTentative || *s.OwnResponse != model.ResponseAccepted {
		t.Fatalf("shown %+v", s)
	}
	f.must(f.s.Respond(ctx, id, model.ResponseTentative, wholeEvent, false, ""))
	if !f.theEvent().IsTentative {
		t.Fatal("not tentative")
	}
	want := []model.EventEdit{respond(model.ResponseAccepted, wholeEvent, true), respond(model.ResponseTentative, wholeEvent, false)}
	if got := f.mustPending(id).Edits; !reflect.DeepEqual(got, want) {
		t.Fatalf("queued %+v", got)
	}
}

func TestAnAnswersCommentIsCleaned(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, " Gladly\r\nsee you\x00 "))
	if got := f.mustPending(id).Edits[0].Comment; got != "Gladly  see you" {
		t.Fatalf("comment %q", got)
	}
}

func TestAnAnswerToOneOccurrenceChangesOnlyIt(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", recurring("u1", invitation()), "")
	f.must(f.s.Respond(ctx, f.theEvent().ID, model.ResponseAccepted, occurrenceOf(utc(2026, 12, 17, 9)), true, ""))
	shown := f.all()
	n, a := model.ResponseNeedsAction, model.ResponseAccepted
	if !slices.Equal(responses(shown), []model.Response{n, a, n, n}) {
		t.Fatalf("answers %v", responses(shown))
	}
	for i, day := range []int{10, 17, 24, 31} {
		if !shown[i].Occurrence.Start.Equal(utc(2026, 12, day, 9)) {
			t.Fatalf("start %v", shown[i].Occurrence.Start)
		}
	}
	if !shown[1].Occurrence.End.Equal(utc(2026, 12, 17, 10)) {
		t.Fatal("the answered occurrence moved")
	}
}

func TestADeclineHidesTheEventButKeepsIt(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
	if len(f.all()) != 0 {
		t.Fatal("still shown")
	}
	kept, ok, _ := f.s.EventByUID(ctx, f.account.ID, "u1", nil)
	if !ok || kept.ID != id || *kept.OwnResponse != model.ResponseDeclined {
		t.Fatalf("kept %+v", kept)
	}
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	if len(f.all()) != 1 {
		t.Fatal("accepting after all does not bring it back")
	}
}

func TestDeletingAnInvitationDeclinesIt(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	f.remote(workHref+"b.ics", recurring("u2", invited(ev{title: "Weekly"}, model.ResponseNeedsAction)), "")
	one := f.titled("Planning")
	f.must(f.s.DeclineByDeleting(ctx, one.ID, wholeEvent))
	if got := f.mustPending(one.ID).Edits; !reflect.DeepEqual(got, []model.EventEdit{respond(model.ResponseDeclined, wholeEvent, true)}) {
		t.Fatalf("queued %+v", got)
	}
	if e, _, _ := f.s.Event(ctx, one.ID, nil); *e.OwnResponse != model.ResponseDeclined {
		t.Fatal("not declined")
	}
	second := model.UTCTime(utc(2026, 12, 17, 9))
	f.must(f.s.DeclineByDeleting(ctx, f.titled("Weekly").ID, model.EditScope{Occurrence: &second}))
	left := f.all()
	if len(left) != 3 || slices.ContainsFunc(left, func(e model.CalendarEvent) bool {
		return e.Occurrence.RecurrenceID != nil && *e.Occurrence.RecurrenceID == second
	}) {
		t.Fatalf("left %d", len(left))
	}
}

func TestAnOwnReminderOnAnInvitationIsAllowed(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.SetOwnReminder(ctx, id, ptr(15), wholeEvent))
	if r := f.theEvent().Occurrence.Details.Reminder; r == nil || *r != 15 {
		t.Fatal("no reminder")
	}
	if got := f.mustPending(id).Edits; len(got) != 1 || got[0].Kind != model.EditOwnReminder || *got[0].Reminder != 15 {
		t.Fatalf("queued %+v", got)
	}
	f.must(f.s.SetOwnReminder(ctx, id, nil, wholeEvent))
	if f.theEvent().Occurrence.Details.Reminder != nil {
		t.Fatal("still a reminder")
	}
	f.must(f.s.SetOwnReminder(ctx, id, ptr(10_000_000), wholeEvent))
	if r := f.theEvent().Occurrence.Details.Reminder; *r != maxReminder {
		t.Fatalf("reminder %d", *r)
	}
}

func TestTheOwnersEditsStillRefuseInvitations(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	expectError(t, f.s.UpdateEvent(ctx, id, meeting("Mine"), nil, wholeEvent), ErrReadOnly)
	expectError(t, f.s.DeleteEvent(ctx, id, wholeEvent), ErrReadOnly)
	if _, ok := f.pendingOf(id); ok {
		t.Fatal("queued")
	}
}

func TestAnAnswerOnAnOwnEventIsRefused(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"b.ics", single("u2", meeting("Own")), "")
	id := f.theEvent().ID
	expectError(t, f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""), ErrReadOnly)
	expectError(t, f.s.SetOwnReminder(ctx, id, ptr(5), wholeEvent), ErrReadOnly)
	expectError(t, f.s.DeclineByDeleting(ctx, id, wholeEvent), ErrReadOnly)
	if f.theEvent().IsInvitation {
		t.Fatal("an own event is an invitation")
	}
	locked := newInviteFixture(t, true)
	locked.remote(workHref+"a.ics", single("u1", invitation()), "")
	expectError(t, locked.s.Respond(ctx, locked.theEvent().ID, model.ResponseAccepted, wholeEvent, true, ""), ErrReadOnly)
}

func TestTheServersCopyReplacesTheAppsCopy(t *testing.T) {
	f := newInviteFixture(t, false)
	app := f.insert(single("inv-1", invitation()))
	created := f.mustPending(app)
	f.must(f.s.EventChangeDone(ctx, app, EventDone{Revision: created.Revision, Href: workHref + "app.ics", ETag: "a1",
		ICS: []byte("INVITE"), Series: single("inv-1", invitation())}))
	f.must(f.s.Respond(ctx, app, model.ResponseAccepted, wholeEvent, true, ""))
	f.must(f.s.SetOwnReminder(ctx, app, ptr(30), wholeEvent))
	f.remote(workHref+"server.ics", single("inv-1", invitation()), "")
	shown := f.all()
	if len(shown) != 1 {
		t.Fatalf("%d shown", len(shown))
	}
	server := shown[0]
	if server.ID == app || server.Origin != model.OriginServer || *server.OwnResponse != model.ResponseAccepted || *server.Occurrence.Details.Reminder != 30 {
		t.Fatalf("server %+v", server)
	}
	gone := f.mustPending(app)
	if len(gone.Edits) != 1 || !isEventDelete(gone.Edits[0]) || gone.Href != workHref+"app.ics" {
		t.Fatalf("app copy %+v", gone)
	}
	got := f.mustPending(server.ID).Edits
	if len(got) != 2 || !reflect.DeepEqual(got[0], respond(model.ResponseAccepted, wholeEvent, true)) || got[1].Kind != model.EditOwnReminder || *got[1].Reminder != 30 {
		t.Fatalf("carried %+v", got)
	}
	if e, _, _ := f.s.EventByUID(ctx, f.account.ID, "inv-1", nil); e.ID != server.ID {
		t.Fatal("the UID finds the app's copy")
	}
}

func TestAServerCopyThatAnsweredKeepsItsOwnAnswer(t *testing.T) {
	f := newInviteFixture(t, false)
	app := f.insert(single("inv-1", invitation()))
	f.must(f.s.Respond(ctx, app, model.ResponseAccepted, wholeEvent, true, ""))
	f.remote(workHref+"server.ics", single("inv-1", invited(ev{}, model.ResponseDeclined)), "")
	kept, ok, _ := f.s.EventByUID(ctx, f.account.ID, "inv-1", nil)
	if !ok || kept.ID == app || *kept.OwnResponse != model.ResponseDeclined {
		t.Fatalf("kept %+v", kept)
	}
	if _, ok := f.pendingOf(kept.ID); ok {
		t.Fatal("the app's answer was carried over the server's")
	}
	if p := f.mustPending(app); len(p.Edits) != 1 || !isEventDelete(p.Edits[0]) {
		t.Fatalf("app copy %+v", p)
	}
}

func TestAnAppCreateThatLandedAtTheServersAddressIsThatObject(t *testing.T) {
	f := newInviteFixture(t, false)
	app := f.insert(single("inv-1", invitation()))
	href, _, _, _ := f.s.EventCreateTarget(ctx, app)
	f.remote(href, single("inv-1", invitation()), "")
	all := f.all()
	if len(all) != 1 || all[0].ID == app || all[0].Origin != model.OriginApp {
		t.Fatalf("shown %+v", all)
	}
	if _, ok := f.pendingOf(app); ok {
		t.Fatal("a delete of the landed create is queued")
	}
}

func TestAMessagesInvitationState(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	first, later := f.message(1), f.message(2)
	if rec, _ := f.s.IsInvitationRecorded(ctx, first); rec {
		t.Fatal("recorded before")
	}
	if _, ok := f.state(first); ok {
		t.Fatal("a state before")
	}
	f.record(InvitationRecord{Message: first, Method: model.MethodRequest, UID: "u1", Event: id, Applied: true})
	if rec, _ := f.s.IsInvitationRecorded(ctx, first); !rec {
		t.Fatal("not recorded")
	}
	s, ok := f.state(first)
	if !ok || s.Method != model.MethodRequest || s.Event == nil || s.Event.ID != id || s.Sequence != 0 || !s.WasApplied || s.IsOutdated || s.Reply != nil {
		t.Fatalf("state %+v", s)
	}
	f.record(InvitationRecord{Message: later, Method: model.MethodRequest, UID: "u1", Sequence: 1, Event: id, Applied: true})
	if s, _ := f.state(first); !s.IsOutdated {
		t.Fatal("the first is not outdated")
	}
	if s, _ := f.state(later); s.IsOutdated || !s.IsUpdate {
		t.Fatalf("later %+v", s)
	}
	spoofed := f.message(3)
	f.record(InvitationRecord{Message: spoofed, Method: model.MethodCancel, UID: "u1", Sequence: 5})
	if s, _ := f.state(spoofed); s.WasApplied {
		t.Fatal("applied")
	}
	if s, _ := f.state(later); s.IsOutdated {
		t.Fatal("what was not applied made it outdated")
	}
}

func TestAReplysStateShowsWhoAnswered(t *testing.T) {
	f := newInviteFixture(t, false)
	m := f.message(1)
	f.record(InvitationRecord{Message: m, Method: model.MethodReply, UID: "u9", Applied: true,
		Reply: &model.InvitationReply{Email: "bo@example.org", Response: model.ResponseAccepted}})
	s, _ := f.state(m)
	if s.Method != model.MethodReply || s.Reply == nil || s.Reply.Email != "bo@example.org" || s.Reply.Response != model.ResponseAccepted || s.Event != nil {
		t.Fatalf("state %+v", s)
	}
}

func TestAnUnreadableInvitationIsRecordedAndNeverRead(t *testing.T) {
	f := newInviteFixture(t, false)
	m := f.message(1)
	f.must(f.s.RecordUnreadableInvitation(ctx, m))
	if rec, _ := f.s.HasInvitationRecord(ctx, m); !rec {
		t.Fatal("not recorded")
	}
	if _, ok := f.state(m); ok {
		t.Fatal("read as an invitation")
	}
	expectError(t, f.s.RecordUnreadableInvitation(ctx, 999), ErrNoSuchMessage)
}

func TestACancelledEventCanBeRemoved(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	live := f.theEvent()
	if live.IsCancelled {
		t.Fatal("cancelled")
	}
	expectError(t, f.s.RemoveCancelled(ctx, live.ID), ErrReadOnly)
	f.remote(workHref+"a.ics", single("u1", invited(ev{status: model.StatusCancelled}, model.ResponseNeedsAction)), "e2")
	cancelled := f.theEvent()
	if !cancelled.IsCancelled {
		t.Fatal("not cancelled")
	}
	f.must(f.s.RemoveCancelled(ctx, cancelled.ID))
	if p := f.mustPending(cancelled.ID); len(f.all()) != 0 || len(p.Edits) != 1 || !isEventDelete(p.Edits[0]) {
		t.Fatalf("queued %+v", p)
	}
}

func TestADoneAnswerQueuesItsReplyOnce(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	first := f.mustPending(id)
	f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
	second := f.mustPending(id)
	done := single("u1", invited(ev{}, model.ResponseAccepted))
	f.respondDone(id, first.Revision, "e2", done, f.reply("<reply@example.org>", "Accepted: Planning"), "")
	if len(f.draftsHeld()) != 1 {
		t.Fatal("no reply")
	}
	f.respondDone(id, first.Revision, "e2", done, f.reply("<reply@example.org>", "Accepted: Planning"), "")
	if len(f.draftsHeld()) != 1 {
		t.Fatal("a second reply")
	}
	f.respondDone(id, second.Revision, "e3", single("u1", invited(ev{}, model.ResponseDeclined)), f.reply("<reply-2@example.org>", "Declined: Planning"), "")
	drafts := f.draftsHeld()
	if len(drafts) != 2 || !drafts[0].HasBody || !drafts[1].HasBody {
		t.Fatalf("drafts %+v", drafts)
	}
	var sends []model.MessageID
	for _, p := range f.pending() {
		if p.Action.Kind == model.ActionSend {
			sends = append(sends, p.Action.Message)
		}
	}
	slices.Sort(sends)
	want := ids(drafts)
	slices.Sort(want)
	if !slices.Equal(sends, want) {
		t.Fatalf("sends %v drafts %v", sends, want)
	}
	if _, ok := f.pendingOf(id); ok {
		t.Fatal("still queued")
	}
}

func TestAServerAnsweredCopyGetsNoReplyFromTheApp(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	f.respondDone(id, f.mustPending(id).Revision, "e2", single("u1", invited(ev{}, model.ResponseAccepted)), f.reply("<r@example.org>", "Accepted"), "s2")
	if len(f.draftsHeld()) != 0 {
		t.Fatal("the app replied")
	}
	if tag, _ := f.s.ScheduleTag(ctx, id); tag != "s2" {
		t.Fatalf("tag %q", tag)
	}
}

func TestTheScheduleTagIsKept(t *testing.T) {
	f := newInviteFixture(t, false)
	_, err := f.s.UpsertRemoteEvent(ctx, RemoteEvent{Calendar: f.cal.ID, Href: workHref + "a.ics", ETag: "e1", ICS: []byte("X"),
		Series: single("u1", invitation()), ScheduleTag: "s1"}, calWindow)
	f.must(err)
	id := f.theEvent().ID
	if tag, _ := f.s.ScheduleTag(ctx, id); tag != "s1" {
		t.Fatalf("tag %q", tag)
	}
	f.must(f.s.SetOwnReminder(ctx, id, ptr(10), wholeEvent))
	f.must(f.s.EventChangeDone(ctx, id, EventDone{Revision: f.mustPending(id).Revision, Href: workHref + "a.ics", ETag: "e2", ICS: []byte("A"),
		Series: single("u1", invited(ev{reminder: ptr(10)}, model.ResponseNeedsAction)), ScheduleTag: "s3"}))
	if tag, _ := f.s.ScheduleTag(ctx, id); tag != "s3" {
		t.Fatalf("tag %q", tag)
	}
}

func TestAConflictOrADiscardClearsAFailedReply(t *testing.T) {
	f := newInviteFixture(t, false)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	accepted := single("u1", invited(ev{}, model.ResponseAccepted))
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	f.respondDone(id, f.mustPending(id).Revision, "e2", accepted, f.reply("<r@example.org>", "Accepted"), "")
	if !f.theEvent().ChangeFailed || !f.theEvent().ReplyFailed {
		t.Fatal("the reply did not fail")
	}
	f.must(f.s.SetOwnReminder(ctx, id, ptr(5), wholeEvent))
	f.must(f.s.EventChangeConflicted(ctx, id, ServerEvent{ETag: "e3", ICS: []byte("S"), Series: accepted}))
	if f.theEvent().ChangeFailed {
		t.Fatal("a conflict kept the failed reply")
	}
	f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
	f.respondDone(id, f.mustPending(id).Revision, "e4", single("u1", invited(ev{}, model.ResponseDeclined)), f.reply("<r2@example.org>", "Declined"), "")
	f.must(f.s.DiscardEventConflict(ctx, id))
	f.must(f.s.RetryEventReply(ctx, id))
	if len(f.pendingEvents()) != 0 {
		t.Fatal("a discarded failure was retried")
	}
}

func TestRetryingAFailedReplyQueuesTheAnswerAgain(t *testing.T) {
	f := newInviteFixture(t, false)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	accepted := single("u1", invited(ev{}, model.ResponseAccepted))
	f.respondDone(id, f.mustPending(id).Revision, "e2", accepted, f.reply("<r@example.org>", "Accepted"), "")
	expectError(t, f.s.RetryEventReply(ctx, id), ErrNoSuchFolder)
	folders := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "Drafts", Name: "Drafts", Kind: model.FolderDrafts, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	f.must(f.s.RetryEventReply(ctx, id))
	if got := f.mustPending(id).Edits; !reflect.DeepEqual(got, []model.EventEdit{respond(model.ResponseAccepted, wholeEvent, true)}) {
		t.Fatalf("queued %+v", got)
	}
	if f.theEvent().ReplyFailed {
		t.Fatal("still failed")
	}
}

// TestAnAnswerGivenUpInFlightStillShowsItsFailedReply: the owner gave the answer up while it was on
// its way, but the server took it; its reply is still owed and shown as failed.
func TestAnAnswerGivenUpInFlightStillShowsItsFailedReply(t *testing.T) {
	f := newInviteFixture(t, false)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	q := f.mustPending(id)
	server := single("u1", invitation())
	f.must(f.s.RestoreEventServerVersion(ctx, id, &server))
	accepted := single("u1", invited(ev{}, model.ResponseAccepted))
	f.respondDone(id, q.Revision, "e2", accepted, f.reply("<r@example.org>", "Accepted"), "")
	f.remote(workHref+"a.ics", accepted, "e2")
	if e := f.theEvent(); !e.ChangeFailed || !e.ReplyFailed {
		t.Fatalf("shown %+v", e)
	}
}

func TestAChangeTheServerRefusedIsNoFailedReply(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	f.must(f.s.EventChangeFailed(ctx, id, f.mustPending(id).Revision))
	if e := f.theEvent(); !e.ChangeFailed || e.ReplyFailed {
		t.Fatalf("shown %+v", e)
	}
}

func TestAnAnswerTheServerSentAnywayIsMarkedUntilANewerOne(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, false, ""))
	f.must(f.s.RespondDone(ctx, id, RespondDone{EventDone: EventDone{Revision: f.mustPending(id).Revision, Href: workHref + "a.ics",
		ETag: "e2", Series: single("u1", invited(ev{}, model.ResponseAccepted))}, RepliedByServer: true}))
	if !f.theEvent().ReplySentByServer {
		t.Fatal("not marked")
	}
	f.must(f.s.Respond(ctx, id, model.ResponseTentative, wholeEvent, true, ""))
	if f.theEvent().ReplySentByServer {
		t.Fatal("still marked under a newer answer")
	}
}

func TestAnInvitationStateCarriesItsOccurrenceAndWhetherTheTimeMoved(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", recurring("u1", invitation()), "")
	id := f.theEvent().ID
	occurrence := model.UTCTime(utc(2026, 12, 17, 9))
	first, update := f.message(1), f.message(2)
	f.record(InvitationRecord{Message: first, Method: model.MethodRequest, UID: "u1", Event: id, Applied: true})
	f.record(InvitationRecord{Message: update, Method: model.MethodRequest, UID: "u1", RecurrenceID: &occurrence, Sequence: 1, Event: id,
		Applied: true, TimeMoved: ptr(true), Title: "Planning"})
	if s, _ := f.state(first); s.RecurrenceID != nil || s.TimeMoved != nil {
		t.Fatalf("first %+v", s)
	}
	s, _ := f.state(update)
	if *s.RecurrenceID != occurrence || s.TimeMoved == nil || !*s.TimeMoved || !s.IsUpdate || s.Title != "Planning" ||
		s.Event == nil || *s.Event.Occurrence.RecurrenceID != occurrence {
		t.Fatalf("update %+v", s)
	}
}

func TestAConflictKeepsTheServersScheduleTag(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	f.must(f.s.EventChangeConflicted(ctx, id, ServerEvent{ETag: "e2", ICS: []byte("S"), Series: single("u1", invited(ev{title: "Moved"}, 0)), ScheduleTag: "s9"}))
	if tag, _ := f.s.ScheduleTag(ctx, id); tag != "s9" {
		t.Fatalf("tag %q", tag)
	}
}

func changeOn(day, sequence int) model.EventSeries {
	return single("u1", invited(ev{day: day, sequence: sequence}, model.ResponseNeedsAction))
}

func organiserChanges(n int) []model.EventEdit {
	return slices.Repeat([]model.EventEdit{{Kind: model.EditOrganiserChange}}, n)
}

// TestAnInvitationChangeOnTheServersCopyIsQueuedForTheServer: RFC 6638 › 3.2.2.2, the organiser's
// change from mail is the client's to store on the server.
func TestAnInvitationChangeOnTheServersCopyIsQueuedForTheServer(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED"), changeOn(12, 1), calWindow))
	if !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 12, 9)) || !reflect.DeepEqual(f.mustPending(id).Edits, organiserChanges(1)) {
		t.Fatalf("shown %+v", f.theEvent())
	}
	if held, _ := f.s.ServerEvent(ctx, id); string(held) != "BEGIN:VCALENDAR" {
		t.Fatal("the server's copy changed")
	}
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED2"), changeOn(13, 2), calWindow))
	if !reflect.DeepEqual(f.mustPending(id).Edits, organiserChanges(2)) {
		t.Fatal("the second is not queued after the first")
	}
	if obj, _ := f.s.EventObject(ctx, id); string(obj) != "MOVED2" {
		t.Fatalf("object %q", obj)
	}
	f.must(f.s.EventChangeDone(ctx, id, EventDone{Revision: f.mustPending(id).Revision - 1, Href: workHref + "a.ics", ETag: "e2",
		ICS: []byte("MOVED"), Series: changeOn(12, 1), BuiltOn: []byte("MOVED")}))
	if _, ok := f.pendingOf(id); !ok {
		t.Fatal("the second is not queued")
	}
	if obj, _ := f.s.EventObject(ctx, id); string(obj) != "MOVED2" {
		t.Fatalf("object %q", obj)
	}
}

func TestAnAppliedChangeHoldsUntilTheServerCatchesUp(t *testing.T) {
	f := newInviteFixture(t, false)
	href := workHref + "a.ics"
	f.remote(href, single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED"), changeOn(12, 1), calWindow))
	f.must(f.s.SettleOrganiserChange(ctx, id, f.mustPending(id).Revision))
	if _, ok := f.pendingOf(id); ok {
		t.Fatal("still queued")
	}
	f.remote(href, single("u1", invitation()), "e2")
	if obj, _ := f.s.EventObject(ctx, id); !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 12, 9)) || string(obj) != "MOVED" {
		t.Fatal("the older server copy replaced the change from mail")
	}
	f.remote(href, changeOn(13, 1), "e3")
	if obj, _ := f.s.EventObject(ctx, id); !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 13, 9)) || string(obj) != "BEGIN:VCALENDAR" {
		t.Fatal("the caught-up server copy is not the event")
	}
}

func TestAHeldOrganiserChangeIsShownWithTheEditsSince(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.SetOwnReminder(ctx, id, ptr(20), wholeEvent))
	f.must(f.s.HoldOrganiserChange(ctx, id, []byte("HELD"), changeOn(14, 2)))
	if obj, _ := f.s.EventObject(ctx, id); string(obj) != "HELD" {
		t.Fatalf("object %q", obj)
	}
	shown := f.theEvent()
	if !shown.Occurrence.Start.Equal(utc(2026, 12, 14, 9)) || shown.Occurrence.Details.Reminder == nil || *shown.Occurrence.Details.Reminder != 20 {
		t.Fatalf("shown %+v", shown.Occurrence)
	}
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED"), changeOn(15, 3), calWindow))
	f.must(f.s.HoldOrganiserChange(ctx, id, []byte("OLDER"), changeOn(14, 2)))
	if obj, _ := f.s.EventObject(ctx, id); string(obj) != "MOVED" {
		t.Fatal("held over a later change from mail")
	}
}

func TestAnInvitationEventIsFoundWithoutAnOccurrence(t *testing.T) {
	f := newInviteFixture(t, false)
	far := invitation()
	far.Title, far.Start, far.End = "Far", model.UTCTime(utc(2028, 6, 1, 9)), model.UTCTime(utc(2028, 6, 1, 10))
	id := f.insert(single("far", far))
	if len(f.all()) != 0 {
		t.Fatal("shown")
	}
	if got, ok, _ := f.s.InvitationEvent(ctx, f.account.ID, "far"); !ok || got != id {
		t.Fatal("not found")
	}
	if _, ok, _ := f.s.InvitationEvent(ctx, f.account.ID, "none"); ok {
		t.Fatal("found nothing")
	}
}

func TestAnInvitationChangeOnAnUnsentAppCopyRewritesTheCreate(t *testing.T) {
	f := newInviteFixture(t, false)
	id := f.insert(single("u1", invitation()))
	href, _, _, _ := f.s.EventCreateTarget(ctx, id)
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED"), changeOn(12, 1), calWindow))
	if !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 12, 9)) {
		t.Fatal("not shown")
	}
	again, ics, _, _ := f.s.EventCreateTarget(ctx, id)
	if again != href || string(ics) != "MOVED" {
		t.Fatalf("target %q %q", again, ics)
	}
	if e := f.mustPending(id).Edits[0]; e.Kind != model.EditCreate || e.Details.Start != model.UTCTime(utc(2026, 12, 12, 9)) {
		t.Fatalf("create %+v", e)
	}
}

func TestAnInvitationChangeWhileTheCreateIsUnderWayIsWrittenAfterIt(t *testing.T) {
	f := newInviteFixture(t, false)
	id := f.insert(single("u1", invitation()))
	href, _, _, _ := f.s.EventCreateTarget(ctx, id)
	sending := f.mustPending(id).Revision
	f.must(f.s.ApplyInvitationChange(ctx, id, []byte("MOVED"), changeOn(12, 1), calWindow))
	f.must(f.s.EventChangeDone(ctx, id, EventDone{Revision: sending, Href: href, ETag: "e1", ICS: []byte("FIRST"), Series: single("u1", invitation())}))
	if !reflect.DeepEqual(f.mustPending(id).Edits, organiserChanges(1)) {
		t.Fatalf("queued %+v", f.mustPending(id).Edits)
	}
	if obj, _ := f.s.EventObject(ctx, id); string(obj) != "MOVED" || !f.theEvent().Occurrence.Start.Equal(utc(2026, 12, 12, 9)) {
		t.Fatal("the change is not held and shown")
	}
}

func TestARetriedDoneOfAnEarlierAnswerSendsNoSecondReply(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	id := f.theEvent().ID
	f.must(f.s.Respond(ctx, id, model.ResponseAccepted, wholeEvent, true, ""))
	accepted := f.mustPending(id)
	acceptedSeries := single("u1", invited(ev{}, model.ResponseAccepted))
	f.respondDone(id, accepted.Revision, "e2", acceptedSeries, f.reply("<a1@example.org>", "Accepted: Planning"), "")
	f.must(f.s.Respond(ctx, id, model.ResponseDeclined, wholeEvent, true, ""))
	declined := f.mustPending(id)
	f.respondDone(id, accepted.Revision, "e2", acceptedSeries, f.reply("<a2@example.org>", "Accepted: Planning"), "")
	if got := subjects(f.draftsHeld()); !slices.Equal(got, []string{"Accepted: Planning"}) {
		t.Fatalf("drafts %v", got)
	}
	f.respondDone(id, declined.Revision, "e3", single("u1", invited(ev{}, model.ResponseDeclined)), f.reply("<d1@example.org>", "Declined: Planning"), "")
	got := subjects(f.draftsHeld())
	slices.Sort(got)
	if !slices.Equal(got, []string{"Accepted: Planning", "Declined: Planning"}) {
		t.Fatalf("drafts %v", got)
	}
}

func TestAcceptingASeriesAnswersEveryOverride(t *testing.T) {
	f := newInviteFixture(t, false)
	moved := invited(ev{day: 17, hour: 13}, model.ResponseNeedsAction)
	s := recurring("u1", invitation())
	s.Overrides = []model.EventOverride{{RecurrenceID: model.UTCTime(utc(2026, 12, 17, 9)), Details: moved}}
	f.remote(workHref+"a.ics", s, "")
	f.must(f.s.Respond(ctx, f.theEvent().ID, model.ResponseAccepted, wholeEvent, true, ""))
	shown := f.all()
	if len(shown) != 4 {
		t.Fatalf("%d shown", len(shown))
	}
	for _, e := range shown {
		if *e.OwnResponse != model.ResponseAccepted || e.IsTentative {
			t.Fatalf("occurrence %+v", e)
		}
	}
}

func TestDecliningOneOfTwoOverridesKeepsTheOther(t *testing.T) {
	f := newInviteFixture(t, false)
	first, second := model.UTCTime(utc(2026, 12, 10, 9)), model.UTCTime(utc(2026, 12, 17, 9))
	f.remote(workHref+"a.ics", model.EventSeries{UID: "u1", Overrides: []model.EventOverride{
		{RecurrenceID: first, Details: invited(ev{day: 10}, 0)}, {RecurrenceID: second, Details: invited(ev{day: 17}, 0)},
	}}, "")
	f.must(f.s.DeclineByDeleting(ctx, f.theEvent().ID, model.EditScope{Occurrence: &first}))
	if left := f.all(); len(left) != 1 || !left[0].Occurrence.Start.Equal(utc(2026, 12, 17, 9)) {
		t.Fatalf("left %d", len(left))
	}
	f.remote(workHref+"b.ics", model.EventSeries{UID: "u2", Overrides: []model.EventOverride{
		{RecurrenceID: first, Details: invited(ev{title: "Other", day: 10}, model.ResponseDeclined)},
		{RecurrenceID: second, Details: invited(ev{title: "Other", day: 17}, 0)},
	}}, "")
	var other []model.CalendarEvent
	for _, e := range f.all() {
		if e.Occurrence.Details.Title == "Other" {
			other = append(other, e)
		}
	}
	if len(other) != 1 || !other[0].Occurrence.Start.Equal(utc(2026, 12, 17, 9)) {
		t.Fatalf("other %d", len(other))
	}
}

// TestADeclinedSeriesShowsOnlyTheOccurrenceAnsweredOtherwise: a series declined as a whole but for
// one occurrence the owner accepted shows only that occurrence.
func TestADeclinedSeriesShowsOnlyTheOccurrenceAnsweredOtherwise(t *testing.T) {
	f := newInviteFixture(t, false)
	s := recurring("u1", invited(ev{}, model.ResponseDeclined))
	s.Overrides = []model.EventOverride{{RecurrenceID: model.UTCTime(utc(2026, 12, 17, 9)), Details: invited(ev{day: 17}, model.ResponseAccepted)}}
	f.remote(workHref+"a.ics", s, "")
	if all := f.all(); len(all) != 1 || !all[0].Occurrence.Start.Equal(utc(2026, 12, 17, 9)) {
		t.Fatalf("shown %d", len(all))
	}
}

func TestInsertingWhatIsNotAnInvitationIsRefused(t *testing.T) {
	f := newInviteFixture(t, false)
	_, err := f.s.InsertInvitation(ctx, InvitationCopy{Series: single("mine", meeting("Own")), UID: "mine", Calendar: f.cal.ID}, calWindow)
	expectError(t, err, ErrReadOnly)
	forwarded := invitation()
	forwarded.Attendees = []model.Attendee{{Email: organiser}, {Email: "list@example.org"}}
	_, err = f.s.InsertInvitation(ctx, InvitationCopy{Series: single("fwd", forwarded), UID: "fwd", Calendar: f.cal.ID}, calWindow)
	expectError(t, err, ErrReadOnly)
	if len(f.all()) != 0 {
		t.Fatal("inserted")
	}
}

func TestAnInvitationChangeOnAnOwnEventIsRefused(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"b.ics", single("u2", meeting("Own")), "")
	id := f.theEvent().ID
	expectError(t, f.s.ApplyInvitationChange(ctx, id, []byte("X"), single("u2", invitation()), calWindow), ErrReadOnly)
	if f.theEvent().Occurrence.Details.Title != "Own" {
		t.Fatal("changed")
	}
}

func TestAMeetingWhoseCancelCameIsCalledOff(t *testing.T) {
	f := newInviteFixture(t, false)
	m := f.message(1)
	f.record(InvitationRecord{Message: m, Method: model.MethodCancel, UID: "u1", Sequence: 3, Applied: true})
	for seq, want := range map[int]bool{2: true, 3: true, 4: false} {
		if got, _ := f.s.IsCalledOff(ctx, f.account.ID, "u1", seq); got != want {
			t.Fatalf("sequence %d: %v", seq, got)
		}
	}
	occurrence := model.UTCTime(utc(2026, 12, 17, 9))
	other := f.message(2)
	f.record(InvitationRecord{Message: other, Method: model.MethodCancel, UID: "u2", RecurrenceID: &occurrence, Applied: true})
	if got, _ := f.s.IsCalledOff(ctx, f.account.ID, "u2", 0); got {
		t.Fatal("one occurrence's cancel calls the meeting off")
	}
}

func meetingOf(attendees ...string) model.EventSeries {
	d := ev{organizer: "anna@example.org"}.details()
	for _, a := range attendees {
		d.Attendees = append(d.Attendees, model.Attendee{Email: a})
	}
	return recurring("m1", d)
}

func TestAGuestsAnswerIsTakenOnlyWhenItIsTheirsAndNotStale(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"m.ics", meetingOf("bo@example.org"), "")
	id := f.theEvent().ID
	take := func(a GuestAnswer) bool {
		t.Helper()
		ok, err := f.s.TakeGuestAnswer(ctx, id, a)
		f.must(err)
		return ok
	}
	stamp := utc(2026, 12, 1, 9)
	if take(GuestAnswer{Guest: "cia@example.org", Response: model.ResponseAccepted, Stamp: stamp}) {
		t.Fatal("an answer from someone not invited was taken")
	}
	if !take(GuestAnswer{Guest: "Bo@Example.org", Response: model.ResponseAccepted, Stamp: stamp}) {
		t.Fatal("the guest's answer was not taken")
	}
	if take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseDeclined, Stamp: stamp.Add(-time.Hour)}) {
		t.Fatal("an earlier answer was taken")
	}
	if !take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseTentative, Stamp: stamp.Add(time.Hour)}) {
		t.Fatal("a later answer was not taken")
	}
	if take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseAccepted, Scope: occurrenceOf(utc(2026, 12, 18, 9))}) {
		t.Fatal("an answer for no occurrence was taken")
	}
	if !take(GuestAnswer{Guest: "bo@example.org", Response: model.ResponseDeclined, Scope: occurrenceOf(utc(2026, 12, 17, 9))}) {
		t.Fatal("an occurrence's answer was not taken")
	}
	p := f.mustPending(id)
	if len(p.Edits) != 3 || p.Edits[0].Kind != model.EditGuestAnswer || p.Edits[0].Email != "bo@example.org" {
		t.Fatalf("queued %+v", p.Edits)
	}
	s, _ := f.series(id)
	if s.Base.Attendees[0].Response != model.ResponseTentative {
		t.Fatalf("series answer %+v", s.Base.Attendees)
	}
}

func TestAGuestsAnswerToAnInvitationIsNotTaken(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"a.ics", single("u1", invitation()), "")
	if ok, _ := f.s.TakeGuestAnswer(ctx, f.theEvent().ID, GuestAnswer{Guest: organiser, Response: model.ResponseAccepted}); ok {
		t.Fatal("an answer to someone else's meeting was taken")
	}
}

func TestAGuestsAnswerLeavesAHeldConflict(t *testing.T) {
	f := newInviteFixture(t, false)
	f.remote(workHref+"m.ics", meetingOf("bo@example.org"), "")
	id := f.theEvent().ID
	f.must(f.s.UpdateEvent(ctx, id, ev{title: "Mine", organizer: "anna@example.org", attendees: []model.Attendee{{Email: "bo@example.org"}}}.details(), weekly(), wholeEvent))
	f.must(f.s.EventChangeConflicted(ctx, id, ServerEvent{ETag: "e2", Series: meetingOf("bo@example.org")}))
	if ok, _ := f.s.TakeGuestAnswer(ctx, id, GuestAnswer{Guest: "bo@example.org", Response: model.ResponseAccepted}); !ok {
		t.Fatal("not taken")
	}
	if f.theEvent().Conflict == nil {
		t.Fatal("the answer settled the owner's conflict")
	}
}

func TestMeetingMailsGoOnceAndAreOwedWithoutDrafts(t *testing.T) {
	f := newInviteFixture(t, false)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
	id, err := f.s.CreateEvent(ctx, ev{organizer: "anna@example.org", attendees: []model.Attendee{{Email: "bo@example.org"}}}.details(), nil, f.cal.ID)
	f.must(err)
	rev := f.mustPending(id).Revision
	mail := MeetingMail{Row: f.reply("<req@example.org>", "Invitation: Meeting").Row, Body: []byte("REQUEST"), Text: "request"}
	done := EventDone{Revision: rev, Href: workHref + "n.ics", ETag: "e1", Series: f.mustSeries(id)}
	f.must(f.s.MeetingChangeDone(ctx, id, done, []MeetingMail{mail}))
	f.must(f.s.MeetingChangeDone(ctx, id, done, []MeetingMail{mail}))
	var owed int
	f.must(f.s.db.QueryRowContext(ctx, `SELECT count(*) FROM meeting_mail_owed`).Scan(&owed))
	if owed != 1 {
		t.Fatalf("%d owed", owed)
	}
	folders := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "Drafts", Name: "Drafts", Kind: model.FolderDrafts, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	f.drafts = f.folderOf(f.account.ID, model.FolderDrafts)
	f.must(f.s.QueueOwedMeetingMails(ctx, f.account.ID))
	if got := subjects(f.draftsHeld()); !slices.Equal(got, []string{"Invitation: Meeting"}) {
		t.Fatalf("drafts %v", got)
	}
	f.must(f.s.db.QueryRowContext(ctx, `SELECT count(*) FROM meeting_mail_owed`).Scan(&owed))
	if owed != 0 {
		t.Fatal("still owed")
	}
	f.must(f.s.DeleteEvent(ctx, id, wholeEvent))
	cancel := mail
	cancel.Row.Subject, cancel.Row.MessageIDHeader, cancel.Row.Thread = "Cancelled: Meeting", "<cancel@example.org>", "cancel"
	f.must(f.s.MeetingDeleteDone(ctx, id, f.mustPending(id).Revision-1, []MeetingMail{cancel}))
	if _, ok := f.series(id); !ok {
		t.Fatal("deleted at an older revision")
	}
	f.must(f.s.MeetingDeleteDone(ctx, id, f.mustPending(id).Revision, []MeetingMail{cancel}))
	if _, ok := f.series(id); ok || len(f.draftsHeld()) != 2 {
		t.Fatal("not deleted with its cancel")
	}
}

func (f *inviteFixture) mustSeries(id model.EventID) model.EventSeries {
	f.t.Helper()
	s, ok := f.series(id)
	if !ok {
		f.t.Fatal("no series")
	}
	return s
}

func TestAResourceNameIsTheUIDsSafeLetters(t *testing.T) {
	for uid, want := range map[string]string{
		"urn:uuid:ABC-123": "ABC-123", "a/b..c@d": "abcd", "åäö-1": "-1", strings.Repeat("x", 80): strings.Repeat("x", 64),
	} {
		if got := ResourceName(uid); got != want {
			t.Fatalf("%q: %q", uid, got)
		}
	}
	if got := ResourceName("///"); len(got) != 36 {
		t.Fatalf("fresh %q", got)
	}
}

func TestAGuestsAnswerOlderThanTheMeetingHeldIsNotTaken(t *testing.T) {
	f := newInviteFixture(t, false)
	s := meetingOf("bo@example.org")
	s.Base.Sequence = 2
	f.remote(workHref+"m.ics", s, "")
	id := f.theEvent().ID
	if ok, _ := f.s.TakeGuestAnswer(ctx, id, GuestAnswer{Guest: "bo@example.org", Response: model.ResponseAccepted, Sequence: 1}); ok {
		t.Fatal("an answer to an older version was taken")
	}
	if ok, _ := f.s.TakeGuestAnswer(ctx, id, GuestAnswer{Guest: "bo@example.org", Response: model.ResponseAccepted, Sequence: 2}); !ok {
		t.Fatal("an answer to the version held was not taken")
	}
}

// EventByUID is the account's event with this UID in its own calendars, at its occurrence with
// this RECURRENCE-ID (the first when nil).
func (s *Store) EventByUID(ctx context.Context, account model.AccountID, uid string, recurrenceID *model.EventTime) (model.CalendarEvent, bool, error) {
	var e model.CalendarEvent
	var ok bool
	err := s.read(ctx, "event by uid", func(tx execer) (err error) {
		e, ok, err = findEvent(ctx, tx, ownByUID, []any{string(account), uid}, recurrenceID)
		return err
	})
	return e, ok, err
}
