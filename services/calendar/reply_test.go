// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The owner's answer to an invitation: written to the copy, its REPLY sent by the server where it
// schedules the copy (RFC 6638 › 3.2.2.3), else mailed by the engine (iMIP, RFC 6047), once.

const organizer = "org@example.org"

type invitationText struct {
	uid, title, method, rule, agent string
	sequence                        int
}

// invitation is a synthetic invitation from organizer to the account, a day after the tests'
// clock, as a calendar object (no METHOD) or, with method, as the iTIP object a mail carries.
func invitationICS(o invitationText) string {
	if o.uid == "" {
		o.uid = "inv1@example.org"
	}
	if o.title == "" {
		o.title = "Planning"
	}
	at := syncNow.Add(24 * time.Hour)
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN"}
	if o.method != "" {
		lines = append(lines, "METHOD:"+o.method)
	}
	agent := ""
	if o.agent != "" {
		agent = ";SCHEDULE-AGENT=" + o.agent
	}
	lines = append(lines, "BEGIN:VEVENT", "UID:"+o.uid, "DTSTAMP:20261101T080000Z", "SEQUENCE:"+strconv.Itoa(o.sequence),
		"DTSTART:"+utcText(at), "DTEND:"+utcText(at.Add(time.Hour)), "SUMMARY:"+o.title,
		"ORGANIZER;CN=Org"+agent+":mailto:"+organizer, "ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:"+organizer,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+own)
	if o.rule != "" {
		lines = append(lines, "RRULE:"+o.rule)
	}
	return icsText(append(lines, "END:VEVENT", "END:VCALENDAR"))
}

func invitationMailText(ics string) []byte {
	return iMIPMail(ics, "REQUEST", organizer, "Invitation: Planning", "")
}

// appCopy is the engine's own copy of the invitation, from its mail: queued as a create, not sent.
func (h *meetHarness) appCopy() model.EventID {
	h.t.Helper()
	h.deliverAndTake(invitationMailText(invitationICS(invitationText{method: "REQUEST"})))
	e := h.onlyEvent()
	if e.Origin != model.OriginApp {
		h.t.Fatalf("origin %v", e.Origin)
	}
	return e.ID
}

// clientAppCopy is the engine's own copy, on the server as the client's to answer from: its first
// answer, tentative, went without a response (RFC 6638 › 7.1).
func (h *meetHarness) clientAppCopy() model.EventID {
	h.t.Helper()
	id := h.appCopy()
	h.respond(id, model.ResponseTentative, false)
	h.round()
	return id
}

// serverInvitation is an invitation the server holds as name (scheduled by it when scheduled),
// synced: its event.
func (h *meetHarness) serverInvitation(ics, name string, scheduled bool) model.EventID {
	h.t.Helper()
	h.caldav.PutEvent(ics, name, h.work())
	if scheduled {
		h.caldav.MarkScheduled(name, h.work())
	}
	h.sync()
	series, err := EventFrom([]byte(ics))
	h.must(err)
	return h.invitationEvent(series.UID)
}

func (h *meetHarness) respond(id model.EventID, r model.Response, sendReply bool) {
	h.t.Helper()
	h.must(h.store.Respond(h.ctx, id, r, model.EditScope{}, sendReply, ""))
}

// offline is the account with its servers out of reach.
func (h *meetHarness) offline() model.Account {
	a := h.account
	a.CalDAV = "http://127.0.0.1:1/"
	a.SMTP = model.Endpoint{Host: "127.0.0.1", Port: 1, Security: a.SMTP.Security}
	return a
}

// replyAttendees are the REPLY's own VEVENT's ATTENDEEs and their PARTSTATs.
func replyAttendees(t *testing.T, m mime.Message) [][2]string {
	t.Helper()
	var out [][2]string
	for _, a := range sentEvent(t, m).All("ATTENDEE") {
		out = append(out, [2]string{address(a.Value), a.Param("PARTSTAT")})
	}
	return out
}

func TestAnAnswerOnTheAppsCopyIsSentByTheServer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, true)
	h.round()

	// RFC 6638 › 3.2.2.3: the server replies to a changed PARTSTAT; the engine mails nothing.
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.rows(model.FolderDrafts)), 0, "drafts")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	// The create held the invitation as it came; the answer was a change to it.
	created := h.caldav.CreatedObjects()
	if len(created) == 0 {
		t.Fatal("nothing created")
	}
	equal(t, davserver.OwnPartstats(created[0].ICS, own), []string{"NEEDS-ACTION"}, "created")
	// A calendar object resource carries no iTIP METHOD (RFC 4791 › 4.1).
	expect(t, !strings.Contains(h.serverObject(h.work()), "METHOD:"), "the object has a METHOD")
}

func TestASentAnswerThenAWithheldOneBeforeTheCreateMailsOnlyTheSentOne(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, true)
	h.respond(id, model.ResponseTentative, false)
	h.round()
	h.round()

	equal(t, len(h.serverReplies()), 0, "server replies")
	equal(t, subjects(h.sent()), []string{"Accepted: Planning"}, "sent")
	equal(t, h.serverPartstats(), []string{"TENTATIVE"}, "partstats")
	expect(t, strings.Contains(h.serverObject(h.work()), "SCHEDULE-AGENT=CLIENT"), "not the client's to answer")
}

func TestAnAnswerRefusedAfterItsCreateLandedIsWrittenNextRound(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.respond(h.appCopy(), model.ResponseAccepted, true)
	// The server changes the object as it stores the create: the answer's If-Match misses.
	h.caldav.ChangeTheNextCreateOnStore()
	h.round()
	h.round()

	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	all := h.events()
	equal(t, len(all), 1, "events")
	for _, e := range all {
		expect(t, e.Conflict == nil && !e.ChangeFailed && e.OwnResponse != nil && *e.OwnResponse == model.ResponseAccepted,
			"event %+v", e)
	}
	equal(t, h.pending(), 0, "pending")
}

func TestOnAServerThatDoesNotScheduleTheEngineMailsEveryAnswerOnce(t *testing.T) {
	h := withMeetings(t, meetOptions{noScheduling: true})
	mine := h.appCopy()
	server := h.serverInvitation(invitationICS(invitationText{uid: "inv2@example.org", title: "Review"}), "inv2", false)
	h.respond(server, model.ResponseAccepted, true)
	h.respond(mine, model.ResponseDeclined, true)
	h.round()
	h.round()

	equal(t, len(h.serverReplies()), 0, "server replies")
	got := subjects(h.sent())
	slices.Sort(got)
	equal(t, got, []string{"Accepted: Review", "Declined: Planning"}, "sent")
	expect(t, CanWithholdReply([]byte(h.eventObject(server)), true, false), "cannot withhold")
}

func TestAnAnswerOnAServerCopyWithoutAScheduleTagIsSentByTheServer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", false)
	equal(t, h.scheduleTag(id), "", "schedule tag")
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
}

func TestAWithheldFirstAnswerMakesTheAppsCopyTheAppsToAnswer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, false)
	h.round()

	expect(t, strings.Contains(h.serverObject(h.work()), "SCHEDULE-AGENT=CLIENT"), "not the client's to answer")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, len(h.serverReplies()), 0, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")

	// The copy says the client handles its replies (RFC 6638 › 7.1): a later answer is mailed.
	h.respond(id, model.ResponseDeclined, true)
	h.round()
	h.round()
	equal(t, subjects(h.sent()), []string{"Declined: Planning"}, "sent")
	equal(t, len(h.serverReplies()), 0, "server replies")
	equal(t, h.serverPartstats(), []string{"DECLINED"}, "partstats")
}

func TestAcceptOnServerCopySendsNoMail(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", true)
	expect(t, h.scheduleTag(id) != "", "no schedule tag")
	h.respond(id, model.ResponseAccepted, true)
	h.round()

	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.rows(model.FolderDrafts)), 0, "drafts")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
}

func TestOfflineAnswerSendsOneReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	// Both servers out of reach: nothing leaves.
	_ = h.roundFor(h.offline())
	// The daemon stopped and started again; the calendar back but not the mail server.
	h.open()
	calendarOnly := h.account
	calendarOnly.SMTP = h.offline().SMTP
	_ = h.roundFor(calendarOnly)
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	// Stopped again, then both servers back: two rounds, one REPLY.
	h.open()
	h.round()
	h.round()
	equal(t, subjects(h.sent()), []string{"Accepted: Planning"}, "sent")
}

func TestChangingTheAnswerSendsANewReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.respond(id, model.ResponseDeclined, true)
	h.round()

	sent := h.sent()
	equal(t, subjects(sent), []string{"Accepted: Planning", "Declined: Planning"}, "sent")
	equal(t, replyAttendees(t, sent[len(sent)-1])[0][1], "DECLINED", "partstat")
	equal(t, h.serverPartstats(), []string{"DECLINED"}, "partstats")
}

func TestReplyCommentIsInTheITIPReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.must(h.store.Respond(h.ctx, id, model.ResponseTentative, model.EditScope{}, true, "Running late,\r\nstart without me\x00"))
	h.round()

	sent := h.sent()
	equal(t, len(sent), 1, "sent")
	comment, ok := sentEvent(t, sent[0]).First("COMMENT")
	if !ok {
		t.Fatal("no COMMENT")
	}
	text := comment.Text()
	expect(t, strings.Contains(text, "Running late,") && strings.Contains(text, "start without me"), "comment %q", text)
	expect(t, !strings.ContainsAny(text, "\r\n\x00"), "comment %q", text)
	equal(t, replyAttendees(t, sent[0])[0][1], "TENTATIVE", "partstat")
	expect(t, strings.Contains(sent[0].TextBody, "Running late"), "the comment is not in the text: %q", sent[0].TextBody)
}

func TestAReplyWithoutACommentHasNone(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.must(h.store.Respond(h.ctx, id, model.ResponseAccepted, model.EditScope{}, true, "  "))
	h.round()
	sent := h.sent()
	if len(sent) == 0 {
		t.Fatal("nothing sent")
	}
	_, ok := sentEvent(t, sent[0]).First("COMMENT")
	expect(t, !ok, "a COMMENT")
}

func TestTwoAnswersSentTogetherEachGetTheirReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.respond(id, model.ResponseTentative, true)
	h.round()
	h.round()
	equal(t, subjects(h.sent()), []string{"Accepted: Planning", "Tentative: Planning"}, "sent")
	equal(t, h.serverPartstats(), []string{"TENTATIVE"}, "partstats")
}

func TestNoResponseSendsNothing(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	onServer, err := h.store.IsOnServer(h.ctx, id)
	h.must(err)
	expect(t, CanWithholdReply([]byte(h.eventObject(id)), onServer, true), "cannot withhold")
	h.respond(id, model.ResponseAccepted, false)
	h.round()

	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, len(h.serverReplies()), 0, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.rows(model.FolderDrafts)), 0, "drafts")
}

func TestReplyIsFiledInSent(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.must(h.mailSyncer().RunActions(h.ctx))

	equal(t, len(h.smtp.Received()), 1, "mail sent")
	equal(t, len(h.imap.Messages("Sent")), 1, "filed")
	var filed []string
	for _, r := range h.rows(model.FolderSent) {
		filed = append(filed, r.Subject)
	}
	equal(t, filed, []string{"Accepted: Planning"}, "sent rows")
	equal(t, len(h.imap.Messages("Drafts")), 0, "drafts on the server")
}

func TestOwnReminderChangeSendsNoReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", true)
	fifteen := 15
	h.must(h.store.SetOwnReminder(h.ctx, id, &fifteen, model.EditScope{}))
	h.round()

	series, err := EventFrom([]byte(h.serverObject(h.work())))
	h.must(err)
	expect(t, series.Base != nil && series.Base.Reminder != nil && *series.Base.Reminder == 15, "reminder not written")
	equal(t, h.serverPartstats(), []string{"NEEDS-ACTION"}, "partstats")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.serverReplies()), 0, "server replies")
	// The server's Schedule-Tag is still the one held.
	expect(t, h.scheduleTag(id) != "", "no schedule tag")
}

func TestConflictOnRespondKeepsTheAnswer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	// Another client changes the object: its ETag moves.
	h.caldav.PutEvent(invitationICS(invitationText{title: "Planning (room)", agent: "CLIENT"}), "inv1", h.work())
	h.respond(id, model.ResponseAccepted, true)
	h.round()

	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, h.serverPartstats(), []string{"NEEDS-ACTION"}, "partstats")
	c := h.onlyEvent().Conflict
	expect(t, c != nil && c.Kind == model.EditRespond && c.Response == model.ResponseAccepted && c.SendReply, "conflict %+v", c)

	h.must(h.store.ApplyEventConflictAgain(h.ctx, id))
	h.round()
	equal(t, subjects(h.sent()), []string{"Accepted: Planning (room)"}, "sent")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
}

func TestAnswerToOneOccurrenceRepliesForIt(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{rule: "FREQ=WEEKLY;COUNT=4", agent: "CLIENT"}), "inv1", false)
	all := h.occurrences(syncNow, syncNow.Add(40*24*time.Hour))
	second := all[1].Occurrence.RecurrenceID
	h.must(h.store.Respond(h.ctx, id, model.ResponseDeclined, model.EditScope{Occurrence: second}, true, ""))
	h.round()

	sent := h.sent()
	if len(sent) == 0 {
		t.Fatal("nothing sent")
	}
	_, ok := sentEvent(t, sent[0]).First("RECURRENCE-ID")
	expect(t, ok, "no RECURRENCE-ID")
	equal(t, replyAttendees(t, sent[0])[0][1], "DECLINED", "partstat")
	// The series stays unanswered; only that occurrence is declined.
	equal(t, h.serverPartstats(), []string{"NEEDS-ACTION", "DECLINED"}, "partstats")
}

func TestAWholeSeriesAnswerRepliesForTheSeriesAndEachOverride(t *testing.T) {
	at := syncNow.Add(24 * time.Hour)
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN",
		"BEGIN:VEVENT", "UID:inv1@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:0",
		"DTSTART:" + utcText(at), "DTEND:" + utcText(at.Add(time.Hour)), "SUMMARY:Planning",
		"RRULE:FREQ=WEEKLY;COUNT=4", "ORGANIZER;CN=Org;SCHEDULE-AGENT=CLIENT:mailto:" + organizer,
		"ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:" + organizer,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + own,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:other@example.org", "END:VEVENT"}
	for week, partstat := range map[int]string{1: "DECLINED", 2: "TENTATIVE"} {
		start := at.Add(time.Duration(week) * 7 * 24 * time.Hour)
		lines = append(lines, "BEGIN:VEVENT", "UID:inv1@example.org", "RECURRENCE-ID:"+utcText(start),
			"DTSTAMP:20261101T080000Z", "SEQUENCE:0", "DTSTART:"+utcText(start.Add(30*time.Minute)),
			"DTEND:"+utcText(start.Add(90*time.Minute)), "SUMMARY:Planning",
			"ORGANIZER;CN=Org;SCHEDULE-AGENT=CLIENT:mailto:"+organizer, "ATTENDEE;CN=Org;PARTSTAT=ACCEPTED:mailto:"+organizer,
			"ATTENDEE;PARTSTAT="+partstat+":mailto:"+own, "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:other@example.org", "END:VEVENT")
	}
	lines = append(lines, "END:VCALENDAR")
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(icsText(lines), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()

	sent := h.sent()
	equal(t, len(sent), 1, "sent")
	c, err := ical.Read(sent[0].Calendar.Data)
	h.must(err)
	var events []ical.Component
	for _, e := range c.Components {
		if e.Name == "VEVENT" {
			events = append(events, e)
		}
	}
	equal(t, len(events), 3, "VEVENTs")
	recurrences := 0
	for _, e := range events {
		equal(t, value(e, "UID"), "inv1@example.org", "uid")
		if _, ok := e.First("RECURRENCE-ID"); ok {
			recurrences++
		}
		attendees := e.All("ATTENDEE")
		equal(t, len(attendees), 1, "attendees")
		equal(t, address(attendees[0].Value), own, "attendee")
		equal(t, attendees[0].Param("PARTSTAT"), "ACCEPTED", "partstat")
	}
	equal(t, recurrences, 2, "overrides")
	equal(t, h.serverPartstats(), []string{"ACCEPTED", "ACCEPTED", "ACCEPTED"}, "partstats")
}

func TestAWithheldAnswerOnACopyScheduledSinceIsSentByTheServerAndSaysSo(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", false)
	h.respond(id, model.ResponseAccepted, false)
	expect(t, !h.event(id).ReplySentByServer, "replied by the server already")
	// The server schedules the copy before the answer leaves, and says so only when asked.
	h.caldav.MarkScheduled("inv1", h.work())
	h.caldav.AnswerPutsWithoutScheduleTag()
	h.round()
	h.round()

	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	expect(t, h.event(id).ReplySentByServer, "not shown as replied by the server")
	expect(t, h.scheduleTag(id) != "", "no schedule tag")
	equal(t, h.pending(), 0, "pending")
}

func TestAWithheldOccurrenceAnswerTheServerSentIsShownOnThatOccurrenceOnly(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{rule: "FREQ=WEEKLY;COUNT=4"}), "inv1", false)
	second := h.occurrences(syncNow, syncNow.Add(40*24*time.Hour))[1].Occurrence.RecurrenceID
	h.must(h.store.Respond(h.ctx, id, model.ResponseTentative, model.EditScope{Occurrence: second}, false, ""))
	h.caldav.MarkScheduled("inv1", h.work())
	h.round()

	flags := func() []bool {
		var out []bool
		for _, o := range h.occurrences(syncNow, syncNow.Add(40*24*time.Hour)) {
			if o.ID == id {
				out = append(out, o.ReplySentByServer)
			}
		}
		return out
	}
	equal(t, flags(), []bool{false, true, false, false}, "flags")
	// A newer answer for that occurrence clears it the moment it is given.
	h.must(h.store.Respond(h.ctx, id, model.ResponseAccepted, model.EditScope{Occurrence: second}, true, ""))
	equal(t, flags(), []bool{false, false, false, false}, "flags")
}

func TestAnswerOverAnUpdateFromMailWritesTheUpdate(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", false)
	update := invitationICS(invitationText{title: "Planning moved", sequence: 1})
	series, err := EventFrom([]byte(update))
	h.must(err)
	h.must(h.store.ApplyInvitationChange(h.ctx, id, []byte(update), series, Window(syncNow, syncZone)))
	h.respond(id, model.ResponseAccepted, true)
	h.runChanges()

	object := h.serverObject(h.work())
	expect(t, strings.Contains(object, "SUMMARY:Planning moved"), "the update is not on the server")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	// What the server holds now is the event: the change from mail is no longer kept apart.
	equal(t, h.eventObject(id), object, "the event's object")
}

func TestTheReplyIsWordedAsGiven(t *testing.T) {
	wording := MeetingWording{Accepted: "Accepterat:", Tentative: "Preliminärt:", Declined: "Avböjt:",
		Line: "%@ har svarat.", Invited: "%@ bjuder in.", Cancelled: "Inställt:", CancelledLine: "%@ ställer in."}
	h := withMeetings(t, meetOptions{wording: &wording})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()

	sent := h.sent()
	if len(sent) == 0 {
		t.Fatal("nothing sent")
	}
	equal(t, sent[0].Subject, "Accepterat: Planning", "subject")
	expect(t, strings.Contains(sent[0].TextBody, h.account.DisplayName+" har svarat."), "text %q", sent[0].TextBody)
}

// An account whose Drafts folder is missing: the answer still reaches the server, the reply is
// owed and shown as failed, and the rest of the calendar goes on.

func (h *meetHarness) dropDrafts() {
	h.t.Helper()
	all, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	h.must(h.store.ReplaceFolders(h.ctx, h.account.ID, slices.DeleteFunc(all, func(f model.Folder) bool { return f.Kind == model.FolderDrafts })))
}

func TestAnAnswerWithoutDraftsIsShownFailedAndRetriedOnce(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.dropDrafts()
	first := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	second := h.serverInvitation(invitationICS(invitationText{uid: "inv2@example.org", title: "Review", agent: "CLIENT"}), "inv2", false)
	h.respond(first, model.ResponseAccepted, true)
	ten := 10
	h.must(h.store.SetOwnReminder(h.ctx, second, &ten, model.EditScope{}))
	h.round()

	// The other change reached the server; the answer did too, its reply is owed.
	objects := h.serverObjects(h.work())
	expect(t, strings.Contains(objects["inv2"], "TRIGGER:-PT10M"), "the reminder is not on the server")
	equal(t, davserver.OwnPartstats(objects["inv1"], own), []string{"ACCEPTED"}, "partstats")
	expect(t, h.event(first).ChangeFailed, "not shown failed")
	equal(t, len(h.pendingChanges()), 0, "pending")
	// Another round: no conflict, nothing sent.
	h.round()
	expect(t, h.event(first).Conflict == nil, "a conflict")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	expect(t, errors.Is(h.store.RetryEventReply(h.ctx, first), store.ErrNoSuchFolder), "retried without Drafts")

	h.must(h.mailSyncer().SyncFolders(h.ctx))
	h.must(h.store.RetryEventReply(h.ctx, first))
	expect(t, !h.event(first).ChangeFailed, "still failed")
	h.round()
	h.round()
	equal(t, subjects(h.sent()), []string{"Accepted: Planning"}, "sent")
	expect(t, !h.event(first).ChangeFailed, "failed again")
}

func TestANewerAnswerReplacesTheHeldOneAndRetryIsANoOp(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.dropDrafts()
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	expect(t, h.event(id).ChangeFailed, "not shown failed")

	h.must(h.mailSyncer().SyncFolders(h.ctx))
	h.respond(id, model.ResponseTentative, true)
	h.round()
	expect(t, !h.event(id).ChangeFailed, "still failed")
	h.must(h.store.RetryEventReply(h.ctx, id))
	equal(t, len(h.pendingChanges()), 0, "pending")
	h.round()

	equal(t, subjects(h.sent()), []string{"Tentative: Planning"}, "sent")
	equal(t, h.serverPartstats(), []string{"TENTATIVE"}, "partstats")
}

func TestAnAnswerWhileDraftsIsMissingReplacesTheHeldOne(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	h.dropDrafts()
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.respond(id, model.ResponseTentative, true)
	h.round()
	expect(t, h.event(id).ChangeFailed, "not shown failed")

	h.must(h.mailSyncer().SyncFolders(h.ctx))
	h.must(h.store.RetryEventReply(h.ctx, id))
	h.round()
	h.round()

	equal(t, subjects(h.sent()), []string{"Tentative: Planning"}, "sent")
	equal(t, h.serverPartstats(), []string{"TENTATIVE"}, "partstats")
	expect(t, !h.event(id).ChangeFailed, "failed")
}

func TestALostAnswerToTheWriteIsNoConflict(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{agent: "CLIENT"}), "inv1", false)
	h.respond(id, model.ResponseAccepted, true)
	h.caldav.DropNextPutAnswer()
	_ = h.roundFor(h.account)
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	h.round()
	h.round()

	equal(t, subjects(h.sent()), []string{"Accepted: Planning"}, "sent")
	e := h.event(id)
	expect(t, e.Conflict == nil && !e.ChangeFailed, "event %+v", e)
	equal(t, h.pending(), 0, "pending")
}

func TestALostAnswerOnAScheduledCopyLeavesTheReplyToTheServer(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.serverInvitation(invitationICS(invitationText{}), "inv1", true)
	h.respond(id, model.ResponseAccepted, true)
	h.caldav.DropNextPutAnswer()
	_ = h.roundFor(h.account)
	h.round()

	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	expect(t, h.event(id).Conflict == nil, "a conflict")
}

func TestTheEngineAnswersOnlyForACopyThatLeavesItToTheClient(t *testing.T) {
	plain, err := ical.Read([]byte(invitationICS(invitationText{})))
	if err != nil {
		t.Fatal(err)
	}
	client, err := ical.Read([]byte(invitationICS(invitationText{agent: "CLIENT"})))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, Route(plain, true), RouteServer, "plain, scheduling")
	equal(t, Route(plain, false), RouteApp, "plain, not scheduling")
	equal(t, Route(client, true), RouteApp, "client, scheduling")
}

func TestAResponseCanBeKeptBackOnlyWhereTheServerWillNotSendIt(t *testing.T) {
	plain := []byte(invitationICS(invitationText{}))
	client := []byte(invitationICS(invitationText{agent: "CLIENT"}))
	// The engine's create still to go: it can say CLIENT (RFC 6638 › 7.1).
	expect(t, CanWithholdReply(plain, false, true), "a create to go")
	// A copy the client answers from.
	expect(t, CanWithholdReply(client, true, true), "the client's copy")
	// A copy on the server that it schedules: never (› 3.2.2.1).
	expect(t, !CanWithholdReply(plain, true, true), "the server's copy")
	expect(t, !CanWithholdReply(nil, true, true), "no copy")
	expect(t, !CanWithholdReply([]byte("not a calendar"), true, true), "an unreadable copy")
	// A server that does not schedule sends nothing: the engine always can keep its answer back.
	expect(t, CanWithholdReply(plain, true, false), "no scheduling")
}

func testAccount() model.Account {
	a := model.NewAccount(model.NewAccountID(), own, model.Endpoint{Host: "127.0.0.1", Port: 1}, model.Endpoint{Host: "127.0.0.1", Port: 1})
	a.DisplayName = "Göran"
	return a
}

func TestHeaderValuesOfTheReplyAreStripped(t *testing.T) {
	// A line break in the title, as an escaped TEXT value carries it.
	c, err := ical.Read([]byte(invitationICS(invitationText{title: `Plan\nning`})))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := ReplyMessage(c, model.ResponseAccepted, nil, testAccount(), EnglishWording, syncNow, "")
	if !ok {
		t.Fatal("no reply")
	}
	expect(t, !strings.ContainsAny(m.Subject, "\r\n"), "subject %q", m.Subject)
	equal(t, m.Subject, "Accepted: Planning", "subject")
	equal(t, len(m.To), 1, "to")
	equal(t, m.To[0].Email, organizer, "to")
	expect(t, m.Calendar != nil && m.Calendar.Method == "REPLY", "calendar %+v", m.Calendar)
}

func TestNoReplyWithoutAnOrganizer(t *testing.T) {
	text := strings.Replace(invitationICS(invitationText{}), "ORGANIZER;CN=Org:mailto:"+organizer+"\r\n", "", 1)
	c, err := ical.Read([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	_, ok := ReplyMessage(c, model.ResponseAccepted, nil, testAccount(), EnglishWording, syncNow, "")
	expect(t, !ok, "a reply")
	broken := strings.Replace(invitationICS(invitationText{}), "mailto:"+organizer+"\r\n", "mailto:org@example.org>,eve@example.org\r\n", 1)
	c, err = ical.Read([]byte(broken))
	if err != nil {
		t.Fatal(err)
	}
	_, ok = ReplyMessage(c, model.ResponseAccepted, nil, testAccount(), EnglishWording, syncNow, "")
	expect(t, !ok, "a reply to an organiser that is no address")
}

// Never two copies of one meeting.

func TestAServerCopyHeldBeforeTheCreateIsTakenInstead(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Work"}, {name: "Home"}}})
	home := h.urls[1]
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, true)
	// The server put its own scheduled copy in another calendar before the engine's create left.
	h.caldav.PutEvent(invitationICS(invitationText{}), "server-copy", home)
	h.caldav.MarkScheduled("server-copy", home)
	h.round()
	h.round()

	equal(t, len(h.serverObjects(h.work())), 0, "objects in Work")
	equal(t, h.requests("PUT", h.work().Path), 0, "PUTs to Work")
	equal(t, len(h.serverObjects(home)), 1, "objects in Home")
	e := h.onlyEvent()
	equal(t, e.Origin, model.OriginServer, "origin")
	expect(t, h.scheduleTag(e.ID) != "", "no schedule tag")
	// The owner's answer is on the server's copy, and the server alone answers the organiser.
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, h.pending(), 0, "pending")
}

func TestACopyInAReadOnlyCalendarIsNeverTakenForTheAppsOwn(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Work"}, {name: "Shared", readOnly: true}}})
	shared := h.urls[1]
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, true)
	// The organiser's copy of the same meeting, in a calendar shared read-only.
	h.caldav.PutEvent(invitationICS(invitationText{}), "organiser-copy", shared)
	h.round()
	h.round()

	equal(t, len(h.serverObjects(h.work())), 1, "objects in Work")
	equal(t, len(h.serverObjects(shared)), 1, "objects in Shared")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, h.pending(), 0, "pending")
}

func TestAScheduledServerCopyAfterTheAppRepliedReplacesTheAppCopyQuietly(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.appCopy()
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	var mine string
	for name := range h.serverObjects(h.work()) {
		mine = name
	}
	// The server schedules the engine's copy too, and adds a copy of its own.
	h.caldav.MarkScheduled(mine, h.work())
	h.caldav.PutEvent(invitationICS(invitationText{}), "server-copy", h.work())
	h.caldav.MarkScheduled("server-copy", h.work())
	h.round()
	h.round()

	equal(t, len(h.events()), 1, "events")
	equal(t, keys(h.serverObjects(h.work())), []string{"server-copy"}, "objects")
	// The app copy's delete told the server not to answer for it: no DECLINED.
	expect(t, !slices.Contains(h.serverReplies(), "DECLINED"), "a DECLINED")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, h.pending(), 0, "pending")
}

func TestAnAnswerOnTheAppCopyGoesToAScheduledServerCopyFoundBeforeTheReply(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Work"}, {name: "Home"}}})
	home := h.urls[1]
	id := h.clientAppCopy()
	equal(t, len(h.serverObjects(h.work())), 1, "objects in Work")
	// The server has scheduled a copy of its own since; the owner answers the engine's copy.
	h.caldav.PutEvent(invitationICS(invitationText{}), "server-copy", home)
	h.caldav.MarkScheduled("server-copy", home)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.round()

	// The server alone answers the organiser, on its own copy; the engine mails nothing.
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, len(h.rows(model.FolderDrafts)), 0, "drafts")
	equal(t, h.serverReplies(), []string{"ACCEPTED"}, "server replies")
	equal(t, len(h.serverObjects(h.work())), 0, "objects in Work")
	e := h.onlyEvent()
	expect(t, h.scheduleTag(e.ID) != "", "no schedule tag")
	expect(t, e.OwnResponse != nil && *e.OwnResponse == model.ResponseAccepted, "own response %v", e.OwnResponse)
	equal(t, h.pending(), 0, "pending")
}

// An unscheduled copy of the meeting elsewhere does not take the answer over before its REPLY.
func TestAnUnscheduledCopyElsewhereLeavesTheReplyToTheEngine(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Work"}, {name: "Home"}}})
	home := h.urls[1]
	id := h.clientAppCopy()
	h.caldav.PutEvent(invitationICS(invitationText{}), "other-copy", home)
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.round()

	// Not scheduled: the server sends nothing for it, so the engine mails the answer (the copy
	// takes the engine's place at the next sync, as any copy of the server's does).
	equal(t, subjects(h.sent()), []string{"Accepted: Planning"}, "sent")
}

func TestAFreshAnswerGoesOverToAScheduledCopyThatHoldsAnotherOne(t *testing.T) {
	h := withMeetings(t, meetOptions{calendars: []namedCalendar{{name: "Work"}, {name: "Home"}}})
	home := h.urls[1]
	id := h.clientAppCopy()
	copyText := strings.Replace(invitationICS(invitationText{}), "PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+own, "PARTSTAT=TENTATIVE:mailto:"+own, 1)
	h.caldav.PutEvent(copyText, "server-copy", home)
	h.caldav.MarkScheduled("server-copy", home)
	h.respond(id, model.ResponseDeclined, true)
	h.round()
	h.round()

	equal(t, h.serverReplies(), []string{"DECLINED"}, "server replies")
	equal(t, len(h.smtp.Received()), 0, "mail sent")
	equal(t, davserver.OwnPartstats(h.serverObjects(home)["server-copy"], own), []string{"DECLINED"}, "partstats")
}

func TestAFailedLookupAfterTheAnswerLandedStillRecordsItAndMailsTheReply(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.clientAppCopy()
	h.respond(id, model.ResponseAccepted, true)
	h.caldav.RefuseNextUIDLookup()
	h.round()
	h.round()

	equal(t, len(h.smtp.Received()), 1, "mail sent")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	e := h.event(id)
	expect(t, e.Conflict == nil && !e.ChangeFailed, "event %+v", e)
	equal(t, h.pending(), 0, "pending")
}

func TestAScheduledCopyAfterTheAppRepliedGetsTheAnswerOnlyWhenItSaysOtherwise(t *testing.T) {
	for _, c := range []struct {
		held    string
		carried bool
	}{{"ACCEPTED", false}, {"TENTATIVE", true}} {
		t.Run(c.held, func(t *testing.T) {
			h := withMeetings(t, meetOptions{})
			id := h.clientAppCopy()
			h.respond(id, model.ResponseAccepted, true)
			h.round()
			equal(t, len(h.smtp.Received()), 1, "mail sent")
			copyText := strings.Replace(invitationICS(invitationText{}), "PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:"+own, "PARTSTAT="+c.held+":mailto:"+own, 1)
			h.caldav.PutEvent(copyText, "server-copy", h.work())
			h.caldav.MarkScheduled("server-copy", h.work())
			h.round()
			h.round()

			want, replies := c.held, []string(nil)
			if c.carried {
				want, replies = "ACCEPTED", []string{"ACCEPTED"}
			}
			equal(t, davserver.OwnPartstats(h.serverObjects(h.work())["server-copy"], own), []string{want}, "partstats")
			equal(t, h.serverReplies(), replies, "server replies")
			equal(t, len(h.smtp.Received()), 1, "mail sent")
			equal(t, len(h.events()), 1, "events")
		})
	}
}

func TestAnAppCreateThatLandedIsTheServersCopy(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	id := h.appCopy()
	h.caldav.DropNextPutAnswer()
	_ = h.calendarSyncer().Sync(h.ctx)
	var mine string
	for name := range h.serverObjects(h.work()) {
		mine = name
	}
	h.caldav.MarkScheduled(mine, h.work())
	h.respond(id, model.ResponseAccepted, true)
	h.round()
	h.round()

	equal(t, len(h.events()), 1, "events")
	equal(t, keys(h.serverObjects(h.work())), []string{mine}, "objects")
	equal(t, h.requests("DELETE", ""), 0, "DELETEs")
	equal(t, h.serverPartstats(), []string{"ACCEPTED"}, "partstats")
	expect(t, !slices.Contains(h.serverReplies(), "DECLINED"), "a DECLINED")
	equal(t, h.pending(), 0, "pending")
}
