// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"testing"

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

func meetingOf(attendees ...string) model.EventSeries {
	d := ev{organizer: "anna@example.org"}.details()
	for _, a := range attendees {
		d.Attendees = append(d.Attendees, model.Attendee{Email: a})
	}
	return recurring("m1", d)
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
