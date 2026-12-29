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

// The owner's own meetings: the guests a CalDAV server that schedules would tell (RFC 6638 ›
// 3.2.1), the engine tells by iMIP (RFC 6047) where the server does not, once each write has
// landed. A new or changed meeting goes to its guests as a REQUEST, a guest taken off gets a
// CANCEL, and a deleted meeting a CANCEL to every guest it had.

// meetingMails are the mails, as drafts, that change owes the meeting's guests, now being the
// meeting as the server holds it (nil: deleted). None for a change that is only the owner's
// answers or reminder, for a meeting someone else organises, or for guests the server tells
// itself.
func (s *Syncer) meetingMails(ctx context.Context, change queued, now *ical.Component) ([]store.MeetingMail, error) {
	if !slices.ContainsFunc(change.Edits, isOrganising) {
		return nil, nil
	}
	schedules, err := s.store.ServerSchedules(ctx, s.account.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	guests := func(meeting ical.Component) []string {
		return ical.MailedAttendees(meeting, s.account.OwnEmails(), schedules)
	}
	// What the guests were last told: the server's object before this change; a create has none.
	var before *ical.Component
	if change.Href != "" && change.ICS != nil {
		if c, err := ical.Read(change.ICS); err == nil {
			before = &c
		}
	}
	var told, invited []string
	if before != nil {
		told = guests(*before)
	}
	stamp := s.now()
	// A forward of the owner's own meeting carries its note to the guests it adds, alone; a later
	// change without a note keeps it.
	note := ""
	for _, e := range change.Edits {
		if e.Kind == model.EditUpdate && e.Comment != "" {
			note = e.Comment
		}
	}
	var sent, noted []ical.ITIPMail
	if now != nil {
		invited = guests(*now)
		if note == "" {
			sent = append(sent, ical.Requests(*now, invited, stamp)...)
		} else {
			var added, kept []string
			for _, g := range invited {
				if slices.Contains(told, g) {
					kept = append(kept, g)
				} else {
					added = append(added, g)
				}
			}
			sent = append(sent, ical.Requests(*now, kept, stamp)...)
			noted = ical.Requests(*now, added, stamp)
		}
		sent = append(sent, ical.OccurrenceCancels(*now, before, invited, stamp)...)
	}
	var off []string
	for _, g := range told {
		if !slices.Contains(invited, g) {
			off = append(off, g)
		}
	}
	if before != nil {
		if cancel, ok := ical.Cancel(*before, off, true, stamp); ok {
			sent = append(sent, ical.ITIPMail{Guests: off, Calendar: cancel})
		}
	}
	var mails []store.MeetingMail
	add := func(all []ical.ITIPMail, note string) {
		for _, m := range all {
			message, ok := meetingMessage(m.Calendar, m.Guests, s.account, s.wording, stamp)
			if !ok {
				continue
			}
			message.TextBody = withNote(message.TextBody, note)
			if d, ok := draft(message, s.account); ok {
				mails = append(mails, d)
			}
		}
	}
	add(sent, "")
	add(noted, note)
	return mails, nil
}

// isOrganising is an edit the organiser makes: the meeting made, changed or deleted.
func isOrganising(e model.EventEdit) bool {
	switch e.Kind {
	case model.EditCreate, model.EditUpdate, model.EditDelete:
		return true
	}
	return false
}

// meetingMessage is the iMIP mail (RFC 6047) of the owner's meeting: from the account to the
// guests (by the name the meeting gives each), the subject the title (after the cancellation's
// prefix for a CANCEL), the plain-text line and the text/calendar part. Every header value is
// stripped of CR, LF and NUL. False without a METHOD, a VEVENT or a guest with an address.
func meetingMessage(calendar ical.Component, guests []string, account model.Account, wording MeetingWording, now time.Time) (mime.Outgoing, bool) {
	methodLine, ok := calendar.First("METHOD")
	event, hasEvent := firstEvent(calendar)
	if !ok || !hasEvent {
		return mime.Outgoing{}, false
	}
	method := methodLine.Value
	names := map[string]ical.Property{}
	for _, c := range calendar.Components {
		for _, a := range c.All("ATTENDEE") {
			key := strings.ToLower(address(a.Value))
			if _, seen := names[key]; !seen {
				names[key] = a
			}
		}
	}
	var to []mime.Address
	for _, g := range guests {
		email := clean(g)
		if !isAddress(email) {
			continue
		}
		name := ""
		if line, ok := names[email]; ok {
			name = clean(line.Param("CN"))
		}
		to = append(to, mime.Address{Name: name, Email: email})
	}
	if len(to) == 0 {
		return mime.Outgoing{}, false
	}
	cancelled := method == string(ical.MethodCancel)
	title := subjectTitle(event)
	subject, line := title, wording.Invited
	if cancelled {
		subject, line = wording.Cancelled, wording.CancelledLine
		if title != "" {
			subject = wording.Cancelled + " " + title
		}
	}
	as := organizingAs(calendar, account)
	line = strings.ReplaceAll(line, "%@", ownName(as))
	if subject == "" {
		subject = line
	}
	return mime.Outgoing{
		From: fromAddress(as), To: to, Subject: clean(subject), TextBody: line, Date: now,
		MessageID: messageID(as.Email), Calendar: &mime.CalendarPart{Method: method, Data: ical.Write(calendar)},
	}, true
}
