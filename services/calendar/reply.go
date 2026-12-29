// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// MeetingWording is the words of the mails about meetings: a reply's subject prefix per answer
// ("Accepted:" and so on) and its plain-text line, the plain-text line of an invitation the owner
// sends, and a cancellation's subject prefix and line; %@ stands for the owner's name. The engine
// has no catalog of its own: the client hands in the wording of the owner's language.
type MeetingWording struct {
	Accepted, Tentative, Declined string
	Line, Invited                 string
	Cancelled, CancelledLine      string
	// Proposed and ProposedLine are a proposal's (a COUNTER's) subject prefix and line;
	// ProposalDeclined and ProposalDeclinedLine its refusal's; Forwarded the line of an invitation
	// the owner forwards.
	Proposed, ProposedLine                 string
	ProposalDeclined, ProposalDeclinedLine string
	Forwarded                              string
}

// EnglishWording is the wording when none is given.
var EnglishWording = MeetingWording{
	Accepted: "Accepted:", Tentative: "Tentative:", Declined: "Declined:",
	Line: "%@ has replied to the invitation.", Invited: "%@ has invited you to this meeting.",
	Cancelled: "Cancelled:", CancelledLine: "%@ has cancelled this meeting.",
	Proposed: "New time proposed:", ProposedLine: "%@ has proposed a new time for this meeting.",
	ProposalDeclined: "New time declined:", ProposalDeclinedLine: "%@ has declined the new time you proposed.",
	Forwarded: "%@ has forwarded this meeting to you.",
}

// prefix is the subject prefix for the answer; false for one that is not a reply.
func (w MeetingWording) prefix(r model.Response) (string, bool) {
	switch r {
	case model.ResponseAccepted:
		return w.Accepted, true
	case model.ResponseTentative:
		return w.Tentative, true
	case model.ResponseDeclined:
		return w.Declined, true
	}
	return "", false
}

// maxTitle is the longest title kept in a subject, in characters.
const maxTitle = 200

// ReplyRoute is who sends the owner's REPLY to an invitation.
type ReplyRoute int

// The routes.
const (
	// RouteServer: the server schedules the copy and answers the organiser (RFC 6638 › 3.2.2.3).
	RouteServer ReplyRoute = iota
	// RouteApp: the engine mails the REPLY (iMIP, RFC 6047).
	RouteApp
)

// Route is RouteServer when the server schedules and the copy leaves it to, else RouteApp.
func Route(calendar ical.Component, serverSchedules bool) ReplyRoute {
	if serverSchedules && !ical.RepliesByClient(calendar) {
		return RouteServer
	}
	return RouteApp
}

// CanWithholdReply is whether "don't send a response" can be kept: only where the server will not
// send one. That is every copy on a server that does not schedule, the engine's own copy whose
// create has not reached the server (onServer false: the create can say SCHEDULE-AGENT=CLIENT),
// and a copy that says it already. On any other copy the server answers the organiser whatever
// the engine writes, and an attendee may not change its SCHEDULE-AGENT (RFC 6638 › 3.2.2.1).
func CanWithholdReply(copy []byte, onServer, serverSchedules bool) bool {
	if !serverSchedules || !onServer {
		return true
	}
	if copy == nil {
		return false
	}
	c, err := ical.Read(copy)
	return err == nil && ical.RepliesByClient(c)
}

// ReplyMessage is the iMIP REPLY mail (RFC 6047) for the owner's answer, built from the stored
// calendar object, never from a received message: from the account to the ORGANIZER, subject
// "<prefix> <title>", the plain-text line and the text/calendar part with only the owner's
// ATTENDEE at the answer. The owner's comment is the REPLY's COMMENT (RFC 5546 › 3.2.3) and
// follows the line in the text. Every header value is stripped of CR, LF and NUL. False when
// there is nothing to reply to: no ORGANIZER that is an address, no ATTENDEE for the account, or
// an answer that is not a reply.
func ReplyMessage(calendar ical.Component, response model.Response, recurrenceID *model.EventTime, account model.Account,
	wording MeetingWording, now time.Time, comment string) (mime.Outgoing, bool) {
	comment = model.EditComment(comment)
	prefix, ok := wording.prefix(response)
	if !ok {
		return mime.Outgoing{}, false
	}
	partstat, ok := partstat(response)
	if !ok {
		return mime.Outgoing{}, false
	}
	var recurrence *ical.Property
	if recurrenceID != nil {
		p := TimeProperty("RECURRENCE-ID", *recurrenceID)
		recurrence = &p
	}
	as := answeringAs(calendar, account)
	reply, ok := ical.Reply(calendar, as.Email, partstat, recurrence, now, comment)
	if !ok {
		return mime.Outgoing{}, false
	}
	event, ok := firstEvent(reply)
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
	text := wording.Line
	line := strings.ReplaceAll(text, "%@", ownName(as))
	body := line
	if comment != "" {
		body = line + "\n\n" + comment
	}
	subject := prefix
	if title := subjectTitle(event); title != "" {
		subject = prefix + " " + title
	}
	return mime.Outgoing{
		From: fromAddress(as), To: []mime.Address{{Name: clean(org.Param("CN")), Email: to}},
		Subject: clean(subject), TextBody: body, Date: now, MessageID: messageID(as.Email),
		Calendar: &mime.CalendarPart{Method: string(ical.MethodReply), Data: ical.Write(reply)},
	}, true
}

// draft is the draft a meeting mail is sent from: its row (placed in Drafts by the store), its
// body and its words for search. False when it cannot be written.
func draft(m mime.Outgoing, account model.Account) (store.MeetingMail, bool) {
	body, err := mime.Write(m, true)
	if err != nil {
		return store.MeetingMail{}, false
	}
	var to []model.Address
	for _, a := range m.To {
		to = append(to, model.Address{Name: a.Name, Email: a.Email})
	}
	preview := m.TextBody
	if runes := []rune(preview); len(runes) > 200 {
		preview = string(runes[:200])
	}
	row := model.MessageRow{Account: account.ID, Thread: model.ThreadID(m.MessageID),
		From: model.Address{Name: m.From.Name, Email: m.From.Email}, To: to, Subject: m.Subject, Preview: preview,
		Date: m.Date, IsRead: true, InboxClass: model.InboxFocused, HasBody: true, ThreadCount: 1,
		MessageIDHeader: m.MessageID}
	return store.MeetingMail{Row: row, Body: body, Text: m.Subject + "\n" + m.TextBody}, true
}

// firstEvent is the calendar's first VEVENT.
func firstEvent(c ical.Component) (ical.Component, bool) {
	for _, e := range c.Components {
		if e.Name == "VEVENT" {
			return e, true
		}
	}
	return ical.Component{}, false
}

// subjectTitle is the event's SUMMARY as a subject carries it: cleaned, at most maxTitle long.
func subjectTitle(event ical.Component) string {
	p, _ := event.First("SUMMARY")
	title := clean(p.Text())
	if runes := []rune(title); len(runes) > maxTitle {
		title = string(runes[:maxTitle])
	}
	return title
}

// asSender is the account's address email with the name it sends under (the account's when it
// has none of its own); the account's own address when email is not one of its.
func asSender(a model.Account, email string) model.SenderAddress {
	s, ok := a.Sender(email)
	if !ok {
		s, _ = a.Sender(a.Email)
	}
	if strings.TrimSpace(s.Name) == "" {
		s.Name = a.DisplayName
	}
	return s
}

// answeringAs is the account's address the invitation invites (the first of them, the account's
// own first, in its first VEVENT), as which the owner answers; the account's own when none is.
func answeringAs(calendar ical.Component, a model.Account) model.SenderAddress {
	event, ok := firstEvent(calendar)
	if !ok {
		return asSender(a, a.Email)
	}
	attendees := event.All("ATTENDEE")
	for _, s := range a.Senders() {
		for _, at := range attendees {
			if strings.EqualFold(address(at.Value), s.Email) {
				return asSender(a, s.Email)
			}
		}
	}
	return asSender(a, a.Email)
}

// organizingAs is the account's address that organizes the meeting (its first VEVENT's
// ORGANIZER), from which its mail goes; the account's own when it is none of them.
func organizingAs(calendar ical.Component, a model.Account) model.SenderAddress {
	if event, ok := firstEvent(calendar); ok {
		if org, ok := event.First("ORGANIZER"); ok {
			return asSender(a, address(org.Value))
		}
	}
	return asSender(a, a.Email)
}

// ownName is the sender's name cleaned, else its address.
func ownName(s model.SenderAddress) string {
	if name := clean(s.Name); name != "" {
		return name
	}
	return s.Email
}

func fromAddress(s model.SenderAddress) mime.Address {
	return mime.Address{Name: clean(s.Name), Email: clean(s.Email)}
}

// messageID is a fresh Message-ID at the sending address's domain.
func messageID(email string) string {
	domain := "outwright.invalid"
	if at := strings.LastIndexByte(email, '@'); at >= 0 && at+1 < len(email) {
		domain = email[at+1:]
	}
	return strings.TrimPrefix(newUID(), "urn:uuid:") + "@" + clean(domain)
}

// clean is text without CR, LF and NUL.
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, text)
}

// isAddress is one @ with something on both sides, and nothing that would break the address out
// of its header.
func isAddress(text string) bool {
	parts := strings.Split(text, "@")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	return !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`<>,;:"()[]\`, r)
	})
}
