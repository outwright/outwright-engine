// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Proposals of a new time and forwards, by mail (RFC 5546 › 3.2.7 COUNTER, › 3.2.8
// DECLINECOUNTER, › 3.2.2.6 forwarding; RFC 6047 iMIP). A server that schedules (RFC 6638) takes
// REQUEST, REPLY and CANCEL only, so these always go as mail from the engine.

// wireTime is a proposed time as a COUNTER writes it: a date as a date, any other time as UTC, so
// the message needs no VTIMEZONE of its own; false for a time that names no instant.
func wireTime(name string, t model.EventTime, zone *time.Location) (ical.Property, bool) {
	if t.IsDate() {
		return TimeProperty(name, t), true
	}
	at, ok := t.Instant(zone, nil)
	if !ok {
		return ical.Property{}, false
	}
	return TimeProperty(name, model.UTCTime(at)), true
}

// withNote is the line, then the note after a blank line when there is one.
func withNote(line, note string) string {
	if note = model.EditComment(note); note != "" {
		return line + "\n\n" + note
	}
	return line
}

// CounterMessage is the iMIP mail of the owner's proposal of a new time, built from the held copy:
// from the address the invitation invites to its ORGANIZER, the answer that goes with it as the
// owner's PARTSTAT, the note as COMMENT and after the line in the text. False as ReplyMessage is,
// and for a time that names no instant.
func CounterMessage(calendar ical.Component, response model.Response, recurrenceID *model.EventTime, proposal model.EventProposal,
	account model.Account, wording MeetingWording, zone *time.Location, now time.Time) (mime.Outgoing, bool) {
	partstat, ok := partstat(response)
	if !ok || response == model.ResponseNeedsAction {
		return mime.Outgoing{}, false
	}
	start, okStart := wireTime("DTSTART", proposal.Start, zone)
	end, okEnd := wireTime("DTEND", proposal.End, zone)
	if !okStart || !okEnd {
		return mime.Outgoing{}, false
	}
	var recurrence *ical.Property
	if recurrenceID != nil {
		p := TimeProperty("RECURRENCE-ID", *recurrenceID)
		recurrence = &p
	}
	note := model.EditComment(proposal.Note)
	as := answeringAs(calendar, account)
	counter, ok := ical.Counter(calendar, as.Email, partstat, recurrence, start, end, note, now)
	if !ok {
		return mime.Outgoing{}, false
	}
	return toOrganizer(counter, ical.MethodCounter, as, wording.Proposed, withNote(strings.ReplaceAll(wording.ProposedLine, "%@", ownName(as)), note), now)
}

// DeclineCounterMessage is the iMIP mail of the owner's refusal of a guest's proposal, built from
// the meeting the owner organises: from its organising address to the guest. False without an
// ORGANIZER or a guest address.
func DeclineCounterMessage(calendar ical.Component, guest string, recurrenceID *model.EventTime, account model.Account,
	wording MeetingWording, now time.Time) (mime.Outgoing, bool) {
	to := clean(address(guest))
	if !isAddress(to) {
		return mime.Outgoing{}, false
	}
	var recurrence *ical.Property
	if recurrenceID != nil {
		p := TimeProperty("RECURRENCE-ID", *recurrenceID)
		recurrence = &p
	}
	decline, ok := ical.DeclineCounter(calendar, to, recurrence, now)
	if !ok {
		return mime.Outgoing{}, false
	}
	held, ok := firstEvent(calendar)
	if !ok {
		return mime.Outgoing{}, false
	}
	as := organizingAs(calendar, account)
	subject := wording.ProposalDeclined
	if title := subjectTitle(held); title != "" {
		subject += " " + title
	}
	return mime.Outgoing{
		From: fromAddress(as), To: []mime.Address{{Email: to}}, Subject: clean(subject),
		TextBody: strings.ReplaceAll(wording.ProposalDeclinedLine, "%@", ownName(as)), Date: now, MessageID: messageID(as.Email),
		Calendar: &mime.CalendarPart{Method: string(ical.MethodDeclineCounter), Data: ical.Write(decline)},
	}, true
}

// ForwardMessage is the invitation the owner holds, mailed on unchanged to people not invited (RFC
// 5546 › 3.2.2.6): from the address it invites, the subject its title, the line and the note in
// the text. They answer its organiser. False without an ORGANIZER or anyone to send it to.
func ForwardMessage(held ical.Component, to []string, note string, account model.Account, wording MeetingWording, now time.Time) (mime.Outgoing, bool) {
	forwarded, ok := ical.Forwarded(held)
	if !ok {
		return mime.Outgoing{}, false
	}
	event, ok := firstEvent(forwarded)
	if !ok {
		return mime.Outgoing{}, false
	}
	var recipients []mime.Address
	seen := map[string]bool{}
	for _, t := range to {
		email := clean(strings.ToLower(strings.TrimSpace(t)))
		if !isAddress(email) || seen[email] {
			continue
		}
		seen[email] = true
		recipients = append(recipients, mime.Address{Email: email})
	}
	if len(recipients) == 0 {
		return mime.Outgoing{}, false
	}
	as := answeringAs(held, account)
	line := strings.ReplaceAll(wording.Forwarded, "%@", ownName(as))
	subject := subjectTitle(event)
	if subject == "" {
		subject = clean(line)
	}
	return mime.Outgoing{
		From: fromAddress(as), To: recipients, Subject: subject, TextBody: withNote(line, note), Date: now, MessageID: messageID(as.Email),
		Calendar: &mime.CalendarPart{Method: string(ical.MethodRequest), Data: ical.Write(forwarded)},
	}, true
}

// toOrganizer is the mail of a guest's message (a COUNTER) to the meeting's ORGANIZER, the subject
// the prefix and the title.
func toOrganizer(calendar ical.Component, method ical.ITIPMethod, as model.SenderAddress, prefix, text string, now time.Time) (mime.Outgoing, bool) {
	event, ok := firstEvent(calendar)
	if !ok {
		return mime.Outgoing{}, false
	}
	org, ok := event.First("ORGANIZER")
	if !ok {
		return mime.Outgoing{}, false
	}
	to := clean(address(org.Value))
	if !isAddress(to) {
		return mime.Outgoing{}, false
	}
	subject := prefix
	if title := subjectTitle(event); title != "" {
		subject = prefix + " " + title
	}
	return mime.Outgoing{
		From: fromAddress(as), To: []mime.Address{{Name: clean(org.Param("CN")), Email: to}},
		Subject: clean(subject), TextBody: text, Date: now, MessageID: messageID(as.Email),
		Calendar: &mime.CalendarPart{Method: string(method), Data: ical.Write(calendar)},
	}, true
}

// counterDraft is the COUNTER mail of an answer that proposes a new time, as a draft; nil for an
// answer without one, or nothing to propose to.
func (s *Syncer) counterDraft(calendar ical.Component, edit model.EventEdit) *store.MeetingMail {
	if edit.Proposal == nil {
		return nil
	}
	message, ok := CounterMessage(calendar, edit.Response, edit.Scope.Occurrence, *edit.Proposal, s.account, s.wording, s.zone(), s.now())
	if !ok {
		return nil
	}
	d, ok := draft(message, s.account)
	if !ok {
		return nil
	}
	return &d
}

// takeCounter keeps a guest's proposal of a new time for the owner's meeting (found by UID; on
// Graph too, where an outside guest's proposal may reach only the mail). The store checks that the
// guest is on the meeting there and that the proposal is not stale.
func (in *intake) takeCounter(ctx context.Context, m ical.ITIPMessage) error {
	a, st := in.account, in.s.store
	if a.CalDAVOff || !slices.Contains(a.OwnEmails(), m.Organizer) || len(m.Attendees) != 1 {
		return nil
	}
	event, ok, err := st.InvitationEvent(ctx, a.ID, m.UID)
	if err != nil || !ok {
		return storeErr(err)
	}
	calendar := m.Calendar
	if data, err := st.EventObject(ctx, event); err == nil && data != nil {
		if held, err := ical.Read(data); err == nil {
			calendar = aligned(m, held, in.zone).Calendar
		}
	}
	series, ok := seriesOfUID(calendar, m.UID)
	if !ok {
		return nil
	}
	p := store.Proposal{Guest: m.Attendees[0].Email, Sequence: m.Sequence, ByMail: true}
	var d model.EventDetails
	switch {
	case series.Base != nil:
		d = *series.Base
	case len(series.Overrides) > 0:
		at := series.Overrides[0].RecurrenceID
		p.Scope, d = model.EditScope{Occurrence: &at}, series.Overrides[0].Details
	default:
		return nil
	}
	if !Proposable(d.Start, d.End, in.zone) {
		return nil
	}
	_, _, note, _ := ical.ProposalOf(m)
	p.EventProposal = model.EventProposal{Start: d.Start, End: d.End, Note: note}
	p.Stamp, _ = ical.Stamp(m)
	_, err = st.TakeProposal(ctx, event, p)
	return storeErr(err)
}

// maxProposalLength is the longest proposed meeting.
const maxProposalLength = 366 * 24 * time.Hour

// Proposable is a proposed time that can be shown and taken: both ends name an instant (or both
// are dates), the end after the start, at most maxProposalLength apart.
func Proposable(start, end model.EventTime, zone *time.Location) bool {
	if start.IsDate() != end.IsDate() {
		return false
	}
	from, okFrom := start.Instant(zone, nil)
	to, okTo := end.Instant(zone, nil)
	return okFrom && okTo && to.After(from) && to.Sub(from) <= maxProposalLength
}

// takeDeclineCounter records the organiser's refusal of the owner's proposal, on the meeting the
// account is invited to.
func (in *intake) takeDeclineCounter(ctx context.Context, m ical.ITIPMessage) error {
	a, st := in.account, in.s.store
	if a.CalDAVOff || slices.Contains(a.OwnEmails(), m.Organizer) {
		return nil
	}
	event, ok, err := st.InvitationEvent(ctx, a.ID, m.UID)
	if err != nil || !ok {
		return storeErr(err)
	}
	var scope model.EditScope
	if m.RecurrenceID != nil {
		if t, ok := TimeOf(*m.RecurrenceID, Zones(m.Calendar)); ok {
			scope.Occurrence = &t
		}
	}
	return storeErr(st.MarkOwnProposalDeclined(ctx, event, scope))
}

// MeetingDraft is the draft a meeting mail is sent from (a forward, a DECLINECOUNTER the owner
// sends from a request); false when it cannot be written.
func MeetingDraft(m mime.Outgoing, account model.Account) (store.MeetingMail, bool) {
	return draft(m, account)
}
