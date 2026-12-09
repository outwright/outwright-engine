// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// The owner's own meetings: where the CalDAV server does not schedule (RFC 6638 › 2), the engine
// mails the guests the REQUEST and CANCEL (iMIP, RFC 6047) once each write has landed. A guest's
// REPLY by mail is written to the meeting where the server does not take REPLYs itself.

// meeting is the owner's meeting tomorrow with guests, its organiser the account.
func meeting(guests []string, title string) model.EventDetails {
	start := syncNow.Add(24 * time.Hour)
	d := model.EventDetails{Title: title, Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)), Organizer: own}
	for _, g := range guests {
		d.Attendees = append(d.Attendees, model.Attendee{Email: g, RSVP: true})
	}
	return d
}

func (h *meetHarness) writable() model.CalendarID {
	h.t.Helper()
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range all {
		if !c.IsReadOnly {
			return c.ID
		}
	}
	h.t.Fatal("no writable calendar")
	return 0
}

func (h *meetHarness) create(d model.EventDetails, rule *model.RecurrenceRule) model.EventID {
	h.t.Helper()
	id, err := h.store.CreateEvent(h.ctx, d, rule, h.writable())
	h.must(err)
	return id
}

// soon is the first event in the coming week.
func (h *meetHarness) soon() model.EventID {
	h.t.Helper()
	all := h.occurrences(syncNow, syncNow.Add(7*24*time.Hour))
	if len(all) == 0 {
		h.t.Fatal("no event this week")
	}
	return all[0].ID
}

// serverMeeting is the meeting Work holds: its UID and each guest's PARTSTAT on the series.
func (h *meetHarness) serverMeeting() (string, map[string]string) {
	h.t.Helper()
	c, err := ical.Read([]byte(h.serverObject(h.work())))
	h.must(err)
	for _, e := range c.Components {
		if _, recurs := e.First("RECURRENCE-ID"); e.Name != "VEVENT" || recurs {
			continue
		}
		partstats := map[string]string{}
		for _, a := range e.All("ATTENDEE") {
			p, ok := a.LookupParam("PARTSTAT")
			if !ok {
				p = "NEEDS-ACTION"
			}
			partstats[strings.ToLower(address(a.Value))] = p
		}
		return value(e, "UID"), partstats
	}
	h.t.Fatal("no series event")
	return "", nil
}

// serverAnswers are guest's PARTSTATs on each VEVENT of Work's meeting, by RECURRENCE-ID ("" for
// the series).
func (h *meetHarness) serverAnswers(guest string) map[string]string {
	h.t.Helper()
	c, err := ical.Read([]byte(h.serverObject(h.work())))
	h.must(err)
	out := map[string]string{}
	for _, e := range c.Components {
		if e.Name != "VEVENT" {
			continue
		}
		for _, a := range e.All("ATTENDEE") {
			if strings.ToLower(address(a.Value)) == guest {
				p, ok := a.LookupParam("PARTSTAT")
				if !ok {
					p = "NEEDS-ACTION"
				}
				out[value(e, "RECURRENCE-ID")] = p
			}
		}
	}
	return out
}

type guestReply struct {
	uid, guest, partstat, sender, stamp string
	sequence                            int
	occurrence                          *time.Time
}

// replyArrives is a guest's iMIP REPLY to the meeting, delivered to the Inbox, read and taken;
// whether the intake says the server's calendars are ahead for it.
func (h *meetHarness) replyArrives(r guestReply) bool {
	h.t.Helper()
	start := syncNow.Add(24 * time.Hour)
	if r.occurrence != nil {
		start = *r.occurrence
	}
	if r.stamp == "" {
		r.stamp = "20261101T090000Z"
	}
	if r.sender == "" {
		r.sender = r.guest
	}
	event := []string{"BEGIN:VEVENT", "UID:" + r.uid, "SEQUENCE:" + strconv.Itoa(r.sequence), "DTSTAMP:" + r.stamp}
	if r.occurrence != nil {
		event = append(event, "RECURRENCE-ID:"+utcText(*r.occurrence))
	}
	event = append(event, "DTSTART:"+utcText(start), "ORGANIZER:mailto:"+own,
		"ATTENDEE;PARTSTAT="+r.partstat+":mailto:"+r.guest, "END:VEVENT")
	ics := icsText(append(append([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REPLY"}, event...), "END:VCALENDAR"))
	lines := []string{"From: <" + r.sender + ">", "To: " + own, "Subject: Accepted: Planning",
		"Date: Thu, 05 Nov 2026 10:00:00 +0000", "Message-ID: <" + newUID()[9:] + "@example.org>",
		"MIME-Version: 1.0", "Content-Type: text/calendar; charset=utf-8; method=REPLY", "", ics}
	// Padded past the sample a sync takes of its text, so it does not come whole with its summary:
	// its body is fetched as the reply is read.
	h.imap.Deliver([]byte(strings.Join(lines, "\r\n")+strings.Repeat("\r\n", 2100)), "INBOX")
	syncer := h.mailSyncer()
	h.must(syncer.SyncFolder(h.ctx, h.folder(model.FolderInbox).ID))
	var ids []model.MessageID
	for _, row := range h.rows(model.FolderInbox) {
		if !row.HasBody {
			h.must(syncer.FetchBody(h.ctx, row.ID))
			ids = append(ids, row.ID)
		}
	}
	behind, err := h.calendarSyncer().TakeInvitations(h.ctx, ids)
	h.must(err)
	return behind
}

func (h *meetHarness) unsettled() bool {
	for _, e := range h.occurrences(syncNow, syncNow.Add(7*24*time.Hour)) {
		if e.Conflict != nil || e.ChangeFailed {
			return true
		}
	}
	return false
}

func TestANewMeetingIsMailedToItsGuestsOnceWhereTheServerDoesNotSchedule(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), nil)
	h.round()
	h.round()

	equal(t, h.methods(), []string{"REQUEST"}, "methods")
	sent := h.sent()
	equal(t, recipients(sent[0]), []string{"bo@example.org", "cy@example.org"}, "to")
	e := sentEvent(t, sent[0])
	equal(t, value(e, "SUMMARY"), "Planning", "summary")
	equal(t, address(value(e, "ORGANIZER")), own, "organizer")
	// Sent from Drafts like any mail: it leaves no draft behind.
	equal(t, len(h.rows(model.FolderDrafts)), 0, "drafts")
}

func TestAGuestIsAddressedByTheNameTheMeetingGivesThem(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	d := meeting(nil, "Planning")
	d.Attendees = []model.Attendee{{Email: "Bo@Example.org", Name: "Bo Berg", RSVP: true}}
	h.create(d, nil)
	h.round()
	h.round()

	sent := h.sent()
	if len(sent) != 1 {
		t.Fatalf("%d sent", len(sent))
	}
	equal(t, recipients(sent[0]), []string{"bo@example.org"}, "to")
	equal(t, sent[0].To[0].Name, "Bo Berg", "name")
}

func TestAServerThatSchedulesSendsTheInvitationsItselfSoTheEngineMailsNone(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	h.round()
	equal(t, len(h.smtp.Received()), 0, "mail sent")
}

func TestAMeetingWithoutGuestsMailsNobody(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting(nil, "Planning"), nil)
	h.round()
	equal(t, len(h.smtp.Received()), 0, "mail sent")
}

func TestAChangeIsMailedToTheGuestsAndAGuestTakenOffGetsACancel(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), nil)
	h.round()
	h.must(h.store.UpdateEvent(h.ctx, h.soon(), meeting([]string{"bo@example.org"}, "Planning, moved"), nil, model.EditScope{}))
	h.round()
	h.round()

	equal(t, h.methods(), []string{"REQUEST", "REQUEST", "CANCEL"}, "methods")
	sent := h.sent()
	equal(t, recipients(sent[1]), []string{"bo@example.org"}, "update to")
	update := sentEvent(t, sent[1])
	p, _ := update.First("SUMMARY")
	equal(t, p.Text(), "Planning, moved", "update summary")
	equal(t, value(update, "SEQUENCE"), "1", "update sequence")
	equal(t, recipients(sent[2]), []string{"cy@example.org"}, "cancel to")
}

func TestADeletedMeetingIsCancelledForItsGuests(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), nil)
	h.round()
	h.must(h.store.DeleteEvent(h.ctx, h.soon(), model.EditScope{}))
	h.round()
	h.round()

	equal(t, h.methods(), []string{"REQUEST", "CANCEL"}, "methods")
	sent := h.sent()
	equal(t, recipients(sent[1]), []string{"bo@example.org", "cy@example.org"}, "cancel to")
	equal(t, value(sentEvent(t, sent[1]), "STATUS"), "CANCELLED", "status")
	equal(t, sent[1].Subject, "Cancelled: Planning", "subject")
}

func TestAChangeWhoseAnswerWasLostIsStillMailedOnce(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), nil)
	h.round()
	h.caldav.DropNextPutAnswer()
	h.must(h.store.UpdateEvent(h.ctx, h.soon(), meeting([]string{"bo@example.org"}, "Moved"), nil, model.EditScope{}))
	_ = h.roundFor(h.account)
	h.round()
	h.round()

	equal(t, h.methods(), []string{"REQUEST", "REQUEST", "CANCEL"}, "methods")
	equal(t, h.pending(), 0, "pending")
	expect(t, !h.unsettled(), "a conflict or failed change is shown")
}

func TestADeleteWhoseAnswerWasLostStillCancels(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	h.caldav.DropNextDeleteAnswer()
	h.must(h.store.DeleteEvent(h.ctx, h.soon(), model.EditScope{}))
	_ = h.roundFor(h.account)
	h.round()
	h.round()

	equal(t, h.methods(), []string{"REQUEST", "CANCEL"}, "methods")
	equal(t, h.pending(), 0, "pending")
}

func TestAMeetingMadeBeforeTheFoldersAreListedIsMailedOnceThereIsADrafts(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true, foldersUnlisted: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.sync()
	equal(t, h.pending(), 0, "pending")

	h.must(h.mailSyncer().SyncFolders(h.ctx))
	h.round()
	h.round()
	equal(t, h.methods(), []string{"REQUEST"}, "methods")
}

// A guest's answer by mail.

func TestAGuestsAnswerByMailIsWrittenToTheMeeting(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"})
	h.round()

	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "ACCEPTED", "bo")
	equal(t, held["cy@example.org"], "NEEDS-ACTION", "cy")
	shown := h.occurrences(syncNow, syncNow.Add(7*24*time.Hour))
	var bo model.Response = -1
	for _, a := range shown[0].Occurrence.Details.Attendees {
		if strings.EqualFold(a.Email, "bo@example.org") {
			bo = a.Response
		}
	}
	equal(t, bo, model.ResponseAccepted, "bo shown")
	// An answer is no change to the meeting: the guests are not mailed again.
	equal(t, h.methods(), []string{"REQUEST"}, "methods")
}

// A guest's answer to the owner's meeting on a server that schedules is the server's to write in
// the organiser's copy: the intake says the calendars are behind, so they are synced for it. Not
// for a meeting the account does not hold (anyone may write a REPLY), nor where the server does
// not schedule and the intake writes the answer itself.
func TestAGuestsAnswerTheServerTookSaysTheCalendarsAreBehind(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	expect(t, !h.replyArrives(guestReply{uid: "unheld@example.org", guest: "bo@example.org", partstat: "ACCEPTED"}),
		"behind for a meeting not held")
	expect(t, h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"}), "not behind")

	own := withMeetings(t, meetOptions{noScheduling: true})
	own.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	own.round()
	ownUID, _ := own.serverMeeting()
	expect(t, !own.replyArrives(guestReply{uid: ownUID, guest: "bo@example.org", partstat: "ACCEPTED"}),
		"behind where the intake writes the answer")
}

func TestAnAnswerFromSomeoneElseOrForAnOlderVersionIsNotTaken(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	h.must(h.store.UpdateEvent(h.ctx, h.soon(), meeting([]string{"bo@example.org"}, "Moved"), nil, model.EditScope{}))
	h.round()
	uid, _ := h.serverMeeting()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", sequence: 0})
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "DECLINED", sequence: 1, sender: "eve@example.org"})
	h.round()

	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "NEEDS-ACTION", "bo")
}

// TestAReplyFromAnotherAddressChangesNothing: a REPLY naming a guest, sent from an address that
// is not that guest's, is recorded naming no one and never reaches the meeting.
func TestAReplyFromAnotherAddressChangesNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	puts := h.puts()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", sender: "eve@example.org"})
	h.round()

	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "NEEDS-ACTION", "bo on the server")
	equal(t, h.puts(), puts, "puts")
	equal(t, h.pending(), 0, "pending")
	for _, row := range h.rows(model.FolderInbox) {
		state, ok := h.invitation(row)
		expect(t, ok && state.Method == model.MethodReply, "the reply is recorded")
		expect(t, state.Reply == nil, "the reply names %v", state.Reply)
	}
}

func TestAServerThatSchedulesTakesTheAnswerItselfSoTheEngineWritesNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	puts := h.puts()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"})
	h.round()
	equal(t, h.puts(), puts, "puts")
}

// weekly is the owner's weekly meeting with bo, four times from tomorrow, on the server: its UID.
func (h *meetHarness) weekly() string {
	rule, _ := model.ParseRule("FREQ=WEEKLY;COUNT=4")
	h.create(meeting([]string{"bo@example.org"}, "Planning"), &rule)
	h.round()
	uid, _ := h.serverMeeting()
	return uid
}

var (
	firstWeek  = syncNow.Add(24 * time.Hour)
	secondWeek = firstWeek.Add(7 * 24 * time.Hour)
)

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestAnAnswerForAnOccurrenceTheMeetingDoesNotHaveIsNotTaken(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	uid := h.weekly()
	notOne := firstWeek.Add(24 * time.Hour)
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", occurrence: &notOne})
	h.round()
	equal(t, keys(h.serverAnswers("bo@example.org")), []string{""}, "answered")

	shown := h.occurrences(secondWeek.Add(-time.Hour), secondWeek.Add(time.Hour))
	at := model.UTCTime(secondWeek)
	h.must(h.store.DeleteEvent(h.ctx, shown[0].ID, model.EditScope{Occurrence: &at}))
	h.round()
	second := secondWeek
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", occurrence: &second})
	h.round()
	equal(t, keys(h.serverAnswers("bo@example.org")), []string{""}, "answered")
}

func TestASeriesAnswerLeavesTheGuestsAnswerForOneOccurrence(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	uid := h.weekly()
	second := secondWeek
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "DECLINED", occurrence: &second})
	h.round()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", stamp: "20261101T100000Z"})
	h.round()

	equal(t, h.serverAnswers("bo@example.org"), map[string]string{"": "ACCEPTED", utcText(secondWeek): "DECLINED"}, "answers")
}

func TestANeedsActionReplyLeavesTheGuestsAnswer(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"})
	h.round()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "NEEDS-ACTION", stamp: "20261101T100000Z"})
	h.round()
	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "ACCEPTED", "bo")
}

// A guest taken off one occurrence of the owner's weekly meeting gets that occurrence's CANCEL.
func TestAGuestTakenOffOneOccurrenceGetsItsCancel(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	rule, _ := model.ParseRule("FREQ=WEEKLY;COUNT=4")
	h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning"), &rule)
	h.round()
	second := model.UTCTime(secondWeek)
	d := meeting([]string{"cy@example.org"}, "Planning")
	d.Start, d.End = second, model.UTCTime(secondWeek.Add(time.Hour))
	h.must(h.store.UpdateEvent(h.ctx, h.soon(), d, nil, model.EditScope{Occurrence: &second}))
	h.round()
	h.round()

	cancels := 0
	for _, m := range h.sent() {
		e := sentEvent(t, m)
		if value(e, "STATUS") != "CANCELLED" {
			continue
		}
		cancels++
		equal(t, recipients(m), []string{"bo@example.org"}, "cancel to")
		expect(t, value(e, "RECURRENCE-ID") != "", "the cancel is of the whole meeting")
	}
	equal(t, cancels, 1, "cancels")
}

func TestAnOlderAnswerOfTheSameVersionDoesNotOverwriteANewerOne(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "DECLINED", stamp: "20261101T100000Z"})
	h.round()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", stamp: "20261101T090000Z"})
	h.round()

	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "DECLINED", "bo")
}

// changedElsewhere changes the meeting's title on the server, as another client would.
func (h *meetHarness) changedElsewhere() {
	for name, text := range h.caldav.Events(h.work()) {
		h.caldav.PutEvent(strings.Replace(text, "SUMMARY:Planning", "SUMMARY:Elsewhere", 1), name, h.work())
	}
}

func TestAnAnswerMeetingAChangeMadeElsewhereIsWrittenOverIt(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	h.changedElsewhere()
	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"})
	h.round()
	h.round()

	_, held := h.serverMeeting()
	equal(t, held["bo@example.org"], "ACCEPTED", "bo")
	expect(t, strings.Contains(h.serverObject(h.work()), "SUMMARY:Elsewhere"), "the change elsewhere is gone")
	expect(t, !h.unsettled(), "a conflict or failed change is shown")
}

func TestAnAnswerLeavesTheOwnersUnsettledConflict(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	h.create(meeting([]string{"bo@example.org"}, "Planning"), nil)
	h.round()
	uid, _ := h.serverMeeting()
	h.changedElsewhere()
	h.must(h.store.UpdateEvent(h.ctx, h.soon(), meeting([]string{"bo@example.org"}, "Mine"), nil, model.EditScope{}))
	h.round()
	expect(t, h.occurrences(syncNow, syncNow.Add(7*24*time.Hour))[0].Conflict != nil, "no conflict")

	h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED"})
	h.round()
	expect(t, h.occurrences(syncNow, syncNow.Add(7*24*time.Hour))[0].Conflict != nil, "the conflict went")
}
