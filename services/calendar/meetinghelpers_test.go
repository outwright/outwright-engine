// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

type inviteText struct {
	uid, method, stamp, title, from, partstat, recurrenceID, rule, start, end, status string
	sequence                                                                          int
	hours                                                                             float64
	attendees                                                                         []string
}

// invite is a synthetic iTIP object: one VEVENT hours after the tests' clock, an hour long.
func invite(o inviteText) string {
	if o.uid == "" {
		o.uid = "inv1@example.org"
	}
	if o.method == "" {
		o.method = "REQUEST"
	}
	if o.hours == 0 {
		o.hours = 24
	}
	if o.stamp == "" {
		o.stamp = "20261101T080000Z"
	}
	if o.title == "" {
		o.title = "Planning"
	}
	if o.from == "" {
		o.from = organizer
	}
	if o.attendees == nil {
		o.attendees = []string{own}
	}
	if o.partstat == "" {
		o.partstat = "NEEDS-ACTION"
	}
	at := syncNow.Add(time.Duration(o.hours * float64(time.Hour)))
	if o.start == "" {
		o.start = "DTSTART:" + utcText(at)
	}
	if o.end == "" {
		o.end = "DTEND:" + utcText(at.Add(time.Hour))
	}
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:" + o.method, "BEGIN:VEVENT",
		"UID:" + o.uid, "DTSTAMP:" + o.stamp, "SEQUENCE:" + strconv.Itoa(o.sequence), o.start, o.end,
		"SUMMARY:" + o.title, "ORGANIZER;CN=Org:mailto:" + o.from}
	if o.recurrenceID != "" {
		lines = append(lines, o.recurrenceID)
	}
	if o.rule != "" {
		lines = append(lines, "RRULE:"+o.rule)
	}
	if o.status != "" {
		lines = append(lines, "STATUS:"+o.status)
	}
	for _, a := range o.attendees {
		lines = append(lines, "ATTENDEE;PARTSTAT="+o.partstat+";RSVP=TRUE:mailto:"+a)
	}
	return icsText(append(lines, "END:VEVENT", "END:VCALENDAR"))
}

type mailText struct{ method, from, subject, date string }

func inviteMail(ics string, o mailText) []byte {
	if o.method == "" {
		o.method = "REQUEST"
	}
	if o.from == "" {
		o.from = organizer
	}
	if o.subject == "" {
		o.subject = "Invitation: Planning"
	}
	return iMIPMail(ics, o.method, o.from, o.subject, o.date)
}

// asHeld is an iTIP object as a calendar object: without its METHOD.
func asHeld(ics string) string { return strings.Replace(ics, "METHOD:REQUEST\r\n", "", 1) }

func at(hours float64) time.Time { return syncNow.Add(time.Duration(hours * float64(time.Hour))) }

func cancelText(o inviteText) string {
	o.method, o.status = "CANCEL", "CANCELLED"
	return invite(o)
}

func (h *meetHarness) serverSeriesIn() []model.EventSeries {
	var out []model.EventSeries
	for _, text := range h.serverObjects(h.work()) {
		c, err := ical.Read([]byte(text))
		h.must(err)
		out = append(out, Series(c)...)
	}
	return out
}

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

// replyAttendees are the REPLY's own VEVENT's ATTENDEEs and their PARTSTATs.
func replyAttendees(t *testing.T, m mime.Message) [][2]string {
	t.Helper()
	var out [][2]string
	for _, a := range sentEvent(t, m).All("ATTENDEE") {
		out = append(out, [2]string{address(a.Value), a.Param("PARTSTAT")})
	}
	return out
}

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
		if strings.HasSuffix(c.Href, h.urls[0].Path) {
			return c.ID
		}
	}
	h.t.Fatalf("no calendar at %s in %+v", h.urls[0].Path, all)
	return 0
}

func (h *meetHarness) create(d model.EventDetails, rule *model.RecurrenceRule) model.EventID {
	h.t.Helper()
	id, err := h.store.CreateEvent(h.ctx, d, rule, h.writable())
	h.must(err)
	return id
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

// counterArrives is a guest's COUNTER for the owner's meeting uid, proposing 48 hours from the
// tests' clock, sent by sender (the guest when empty) to path.
func (h *meetHarness) counterArrives(uid, guest, sender, path string) {
	h.t.Helper()
	if sender == "" {
		sender = guest
	}
	ics := invite(inviteText{uid: uid, method: "COUNTER", from: own, attendees: []string{guest}, partstat: "TENTATIVE", hours: 48})
	h.receive(inviteMail(ics, mailText{method: "COUNTER", from: sender, subject: "New time proposed: Planning"}), path)
}

func (h *meetHarness) proposalsOf(id model.EventID) int {
	h.t.Helper()
	got, err := h.store.Proposals(h.ctx, id)
	h.must(err)
	return len(got)
}

// proposal48 is a proposal 48 hours from the tests' clock, an hour long.
func proposal48() model.EventProposal {
	at := syncNow.Add(48 * time.Hour)
	return model.EventProposal{Start: model.UTCTime(at), End: model.UTCTime(at.Add(time.Hour)), Note: "Thursday works better."}
}

// workIn is a calendar of its own on the server, the one the harness's helpers and the account's
// invitations go to from here on.
func (h *meetHarness) workIn(name string) {
	h.t.Helper()
	h.urls[0] = h.caldav.AddCalendar(name, davserver.Calendar{})
	h.sync()
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range cals {
		if c.Name == name {
			h.must(h.store.SetDefaultCalendar(h.ctx, c.ID))
		}
	}
}

// appCopy is the engine's own copy of an invitation from its mail: queued as a create, not sent.
func (h *meetHarness) appCopy(uid string) model.EventID {
	h.t.Helper()
	h.deliverAndTake(invitationMailText(invitationICS(invitationText{method: "REQUEST", uid: uid})))
	id := h.invitationEvent(uid)
	if e := h.event(id); e.Origin != model.OriginApp {
		h.t.Fatalf("origin %v", e.Origin)
	}
	return id
}

// since is the mail the fake SMTP server took after the first n.
func (h *meetHarness) since(n int) []mime.Message { return h.sent()[n:] }
