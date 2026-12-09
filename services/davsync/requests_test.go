// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
)

// An answer's comment goes only with a reply: kept back with the reply, it is not queued with
// the answer; sent with it, it is.
func TestACommentIsQueuedOnlyWithAReply(t *testing.T) {
	h := newHarness(t)
	h.caldav.StopAutoScheduling()
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	invitation := func(uid string) string {
		return eventText(uid, "Planning "+uid, 24, "", "ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:org@example.org",
			"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+imapserver.User)
	}
	h.caldav.PutEvent(invitation("kept"), "kept", work)
	h.caldav.PutEvent(invitation("sent"), "sent", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	ids := map[string]model.EventID{}
	for _, e := range h.all() {
		ids[e.Occurrence.Details.Title] = e.ID
	}
	for title, reply := range map[string]bool{"Planning kept": false, "Planning sent": true} {
		sent, err := s.Respond(h.ctx, ids[title], model.ResponseAccepted, model.EditScope{}, reply, "Might be late.", false)
		if err != nil || sent != reply {
			t.Fatalf("%s: sent %v, %v", title, sent, err)
		}
	}
	pending, err := h.store.PendingEventChanges(h.ctx, h.account.ID)
	h.must(err)
	comments := map[model.EventID]string{}
	for _, p := range pending {
		for _, e := range p.Edits {
			if e.Kind == model.EditRespond {
				comments[p.Event] = e.Comment
			}
		}
	}
	if got := comments[ids["Planning kept"]]; got != "" {
		t.Errorf("kept back with the reply, the comment is queued: %q", got)
	}
	if got := comments[ids["Planning sent"]]; got != "Might be late." {
		t.Errorf("sent with the reply, the comment is %q", got)
	}
}

// A Graph account's answer can always go without a reply: Graph's answer actions take
// sendResponse false, so no reply is sent whatever the CalDAV scheduling of the account said.
func TestAGraphAccountsAnswerCanGoWithoutAReply(t *testing.T) {
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("inv", "Planning", 24, "", "ORGANIZER:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:org@example.org", "ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+imapserver.User), "inv", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	all := h.all()
	if len(all) != 1 {
		t.Fatalf("events %d", len(all))
	}
	if withholdable, err := s.CanWithholdReply(h.ctx, all[0]); err != nil || withholdable {
		t.Fatalf("on a server that schedules: %v, %v", withholdable, err)
	}
	h.account.CalendarVia = model.CalendarViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	if withholdable, err := s.CanWithholdReply(h.ctx, all[0]); err != nil || !withholdable {
		t.Errorf("over Graph: %v, %v", withholdable, err)
	}
}

// The owner's own changes are told as a sync's are, at once: an engine that syncs nothing (the
// one-shot sample) still tells its clients the event it made, changed and deleted.
func TestTheOwnersOwnChangesAreTold(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	cal := h.calendarNamed("Work")
	start := fixedNow.Add(2 * time.Hour)
	d := model.EventDetails{Title: "Lunch", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}
	id, err := s.CreateEvent(h.ctx, d, nil, cal)
	h.must(err)
	d.Title = "Long lunch"
	h.must(s.UpdateEvent(h.ctx, id, d, nil, model.EditScope{}))
	h.must(s.DeleteEvent(h.ctx, id, model.EditScope{}))
	told, _ := h.events.told()
	account := string(h.account.ID)
	// A deleted event stays held, hidden, until its delete reaches the server: told changed, as a
	// sync tells it.
	if !slices.Equal(told, []string{account + " +1 ~0 -0", account + " +0 ~1 -0", account + " +0 ~1 -0"}) {
		t.Fatalf("told %v", told)
	}
	h.events.mu.Lock()
	calendars := slices.Clone(h.events.calendars)
	h.events.mu.Unlock()
	for i, c := range calendars {
		if !slices.Equal(c, []model.CalendarID{cal}) {
			t.Errorf("%d: calendars %v, want the event's", i, c)
		}
	}
}

// The owner's own contacts and answers are told at once as well: a contact made, changed and
// deleted, and an invitation answered.
func TestTheOwnersOwnContactsAndAnswersAreTold(t *testing.T) {
	h := newHarness(t)
	h.caldav.StopAutoScheduling()
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	h.caldav.PutEvent(eventText("inv", "Planning", 24, "", "ORGANIZER:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+imapserver.User), "inv", work)
	h.carddav.AddBook("Friends", false)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	books, err := s.AddressBooks(h.ctx)
	h.must(err)
	if len(books) != 1 {
		t.Fatalf("books %v", books)
	}
	before, _ := h.events.told()
	id, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Bo"}, books[0].ID)
	h.must(err)
	h.must(s.UpdateContact(h.ctx, id, model.ContactDetails{GivenName: "Bo", FamilyName: "Berg"}))
	h.must(s.DeleteContact(h.ctx, id))
	_, contacts := h.events.told()
	account := string(h.account.ID)
	if len(contacts) < 3 || !slices.Equal(contacts[len(contacts)-3:], []string{account + " +1 ~0 -0", account + " +0 ~1 -0", account + " +0 ~1 -0"}) {
		t.Errorf("contacts told %v", contacts)
	}
	planning := h.all()[0].ID
	_, err = s.Respond(h.ctx, planning, model.ResponseAccepted, model.EditScope{}, true, "", false)
	h.must(err)
	after, _ := h.events.told()
	if !slices.Equal(after[len(before):], []string{account + " +0 ~1 -0"}) {
		t.Errorf("the answer told %v", after[len(before):])
	}
}
