// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package calendar is the calendar commands: listing the calendars and their events and reading
// one (read), making and changing events (change), deleting them (delete), answering an
// invitation (send), and subscribing to a published calendar (accounts). Ids on the wire are
// opaque text: a calendar k<n>, an event e<n>; one occurrence of a series is named by its event
// and its occurrence, a token a list gave that carries none of the event's text. Only the fields that are ours (ids, times, codes, kinds,
// flags) are listed in a command's Trusted; a title, place, notes, a name or an address is
// someone's text, framed by a client that hands an answer to a model.
package calendar

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Changes is told an account's queue grew, so the change is sent and its reminder moves
// (mail.Coordinator.Changed).
type Changes interface {
	Changed(model.AccountID)
}

// InvitationTaker sees that a message's invitation is taken into the calendar when its record is
// missing: its body fetched, the intake run (mail.Coordinator.TakeInvitation).
type InvitationTaker interface {
	TakeInvitation(context.Context, model.MessageID) error
}

// Deps is what the calendar commands work with. Invitations may be nil: a lookup then answers
// from what the calendar holds.
type Deps struct {
	DAV         *davsync.Service
	Mail        Changes
	Invitations InvitationTaker
	// Limits are the sizes of a page and a meeting; zero is today's.
	Limits Limits
}

// Limits are the most events a page shows (DefaultLimit when a page asks for none, at most
// MaxLimit; 50 and 200) and the most guests a meeting has (MaxGuests, 100).
type Limits struct{ DefaultLimit, MaxLimit, MaxGuests int }

func (d Deps) changed(account model.AccountID) {
	if d.Mail != nil && account != "" {
		d.Mail.Changed(account)
	}
}

// The command line's groups: events, which a person uses every day, and the calendars themselves,
// set up once.
const (
	eventsGroup    = "Events"
	calendarsGroup = "Calendars"
)

// The codes of a calendar command's failure, beside the protocol's own.
const (
	// CodeNotEditable: not the owner's to change this way: an invitation (answered with
	// calendar.respond), an event the owner organises (not answered), a read-only or subscribed
	// calendar.
	CodeNotEditable = "not_editable"
	// CodeHasGuests: a meeting with guests, whom a change or delete would mail; it is changed with
	// calendar.update_meeting, cancelled with calendar.cancel_meeting (sends).
	CodeHasGuests = "has_guests"
	// CodeNoGuests: a meeting command on an event without guests (none invited either): it is
	// changed with calendar.update, deleted with calendar.delete.
	CodeNoGuests = "no_guests"
	// CodeNoCalendars: the account keeps no calendars here (CalDAV off, or none found).
	CodeNoCalendars = "no_calendars"
	// CodeUnreadable: the event's copy cannot be read, so it is not changed.
	CodeUnreadable = "unreadable"
	// CodeNoFolder: the account has no Drafts folder, where an answer's reply mail waits to be sent.
	CodeNoFolder = "no_folder"
	// CodeNoConflict: the event holds no conflict to resolve.
	CodeNoConflict = "no_conflict"
	// CodeRuleUnsupported: the calendar cannot hold the rule (a Microsoft 365 calendar holds only
	// what Graph's patterns can say).
	CodeRuleUnsupported = "rule_unsupported"
	// CodeSubscriptionFailed: a published calendar could not be fetched or read; the payload's
	// failure says why.
	CodeSubscriptionFailed = "subscription_failed"
)

// failure is a service's error as the command's answer: a code a client tells apart. No text of
// an event or address is in it.
func failure(err error) error {
	switch {
	case errors.Is(err, davsync.ErrNotFound):
		return commands.Fail(protocol.CodeNotFound, "There is no such event or calendar.")
	case errors.Is(err, davsync.ErrNotEditable):
		return commands.Fail(CodeNotEditable, "That can't be changed: the calendar is read-only, or the event is someone else's.")
	case errors.Is(err, davsync.ErrNoService):
		return commands.Fail(CodeNoCalendars, "That account has no calendars here.")
	case errors.Is(err, davsync.ErrUnreadable):
		return commands.Fail(CodeUnreadable, "The server's copy of the event can't be read, so it is left as it is.")
	case errors.Is(err, davsync.ErrWouldSend):
		return commands.Fail(protocol.CodeRefused, "You let agents only write drafts, and this calendar's server sends the answer itself.")
	case errors.Is(err, davsync.ErrNoDrafts):
		return commands.Fail(CodeNoFolder, "The account has no Drafts folder, where the reply waits to be sent.")
	case errors.Is(err, davsync.ErrNoConflict):
		return commands.Fail(CodeNoConflict, "The event has no conflict to settle.")
	case errors.Is(err, davsync.ErrBadAddress):
		return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That is not a calendar's link: it starts with https:// or webcal://.",
			Param: "address"}
	}
	return err
}

// subscriptionFailure is why a published calendar could not be fetched, as a person reads it.
func subscriptionFailure(why string) string {
	switch model.SubscriptionFailure(why) {
	case model.FailureUnreachable:
		return "its server could not be reached."
	case model.FailureUnshared:
		return "it is no longer shared with you."
	case model.FailureUnpublished:
		return "it is no longer published there."
	case model.FailureNotCalendar:
		return "the link does not lead to a calendar."
	case model.FailureTooLarge:
		return "it is too large."
	case model.FailureNoAddress:
		return "its link is missing; subscribe to it again."
	}
	return "its server answered with an error."
}

// Calendar is one calendar of calendar.list. Name is the server's or the feed's.
type Calendar struct {
	ID       string `json:"id"`
	Account  string `json:"account,omitempty"`
	Name     string `json:"name"`
	Color    string `json:"color"`
	ReadOnly bool   `json:"read_only,omitempty"`
	Default  bool   `json:"default,omitempty"`
	// Subscribed: a published calendar the owner subscribed to, of no account, read-only.
	Subscribed bool `json:"subscribed,omitempty"`
	// Failure is why a subscribed calendar's last fetch failed; empty when it went through.
	Failure string `json:"failure,omitempty"`
	// Host is a subscribed calendar's address's host, never the address; FetchedAt the RFC 3339
	// time in UTC of its last fetch that went through, left out when none did.
	Host      string `json:"host,omitempty"`
	FetchedAt string `json:"fetched_at,omitempty"`
	// Refused counts the objects the server gave that could not be read.
	Refused int `json:"refused,omitempty"`
	// Untrusted names the fields above that are someone else's text (protocol.UntrustedFields):
	// a subscribed calendar's name its feed gave, until the owner renames it.
	Untrusted []string `json:"untrusted,omitempty"`
	// Organizers are the account's extra addresses a new meeting in the calendar can be
	// organised from (calendar.create_meeting's and calendar.save's from); none where the
	// calendar's server sends invitations only from the account's own address (Graph).
	Organizers []string `json:"organizers,omitempty"`
}

// CalendarsAnswer is calendar.list's answer.
type CalendarsAnswer struct {
	Calendars []Calendar `json:"calendars"`
}

// Person is an organiser or a guest: an address and a name, both someone's text.
type Person struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Attendee is one guest of a meeting and their answer.
type Attendee struct {
	Name     string `json:"name,omitempty"`
	Email    string `json:"email"`
	Response string `json:"response"`
	Role     string `json:"role,omitempty"`
}

// Event is one occurrence of an event. Start and End are RFC 3339 times, or for an all-day event
// days, End its last day. Occurrence names one occurrence of a series, for the commands that take
// it. Notes is the whole text, in every list; Organizer and Attendees are given by calendar.event
// only.
type Event struct {
	ID         string `json:"id"`
	Calendar   string `json:"calendar"`
	Account    string `json:"account,omitempty"`
	Occurrence string `json:"occurrence,omitempty"`
	Start      string `json:"start"`
	End        string `json:"end"`
	AllDay     bool   `json:"all_day,omitempty"`
	Title      string `json:"title"`
	Place      string `json:"place,omitempty"`
	Series     bool   `json:"series,omitempty"`
	Status     string `json:"status"`
	ShowAs     string `json:"show_as"`
	// Invitation: someone else's meeting the owner is asked to; Response is the owner's answer.
	Invitation bool   `json:"invitation,omitempty"`
	Response   string `json:"response,omitempty"`
	Editable   bool   `json:"editable,omitempty"`
	Reminder   *int   `json:"reminder,omitempty"`

	Notes string `json:"notes,omitempty"`
	// Join is the link that joins the event's online meeting, from its structured data (the
	// organizer's, so not trusted); omitted for none.
	Join          string     `json:"join,omitempty"`
	Organizer     *Person    `json:"organizer,omitempty"`
	Attendees     []Attendee `json:"attendees,omitempty"`
	AttendeesMore int        `json:"attendees_more,omitempty"`
	Private       bool       `json:"private,omitempty"`

	// What calendar.event adds for the app's details. Rule is the series' RRULE value when it
	// repeats by a rule, RuleParts the same rule in parts; Zone and ZoneOffset as an invitation's.
	Rule      string                `json:"rule,omitempty"`
	RuleParts *model.RecurrenceRule `json:"rule_parts,omitempty"`
	// Repeat is Rule in the words calendar.create's repeat takes, which make the same rule again;
	// empty when the rule has no such words (an RRULE the editor does not offer).
	Repeat     string `json:"repeat,omitempty"`
	Zone       string `json:"zone,omitempty"`
	ZoneOffset *int   `json:"zone_offset,omitempty"`
	// Conflict is how many of the owner's changes a conflict holds; ChangeFailed that the server
	// refused the owner's last change (calendar.discard_failed).
	Conflict     int  `json:"conflict,omitempty"`
	ChangeFailed bool `json:"change_failed,omitempty"`
	// ReplyFailed, ReplySentByServer, CanAnswer, CanRemove and CanWithholdReply as an invitation's.
	ReplyFailed       bool `json:"reply_failed,omitempty"`
	ReplySentByServer bool `json:"reply_sent_by_server,omitempty"`
	CanAnswer         bool `json:"can_answer,omitempty"`
	CanRemove         bool `json:"can_remove,omitempty"`
	CanWithholdReply  bool `json:"can_withhold_reply,omitempty"`
	// Proposals are the guests' proposals of a new time for the owner's meeting
	// (calendar.accept_proposal, calendar.decline_proposal); OwnProposal the new time the owner
	// proposed on an invitation. CanPropose: calendar.propose is for the owner (an invitation
	// they can answer, whose organiser allows proposals). CanForward: calendar.forward is for the
	// owner; ForwardNote: a forward carries the owner's note (its invitation goes as a mail of the
	// engine's, or through Microsoft's forward).
	Proposals   []Proposal   `json:"proposals,omitempty"`
	OwnProposal *OwnProposal `json:"own_proposal,omitempty"`
	CanPropose  bool         `json:"can_propose,omitempty"`
	CanForward  bool         `json:"can_forward,omitempty"`
	ForwardNote bool         `json:"forward_note,omitempty"`
}

// Proposal is a guest's proposal of a new time: who, for which occurrence (left out for the whole
// event), the times as an event's, and the guest's note.
type Proposal struct {
	Guest      string `json:"guest"`
	Occurrence string `json:"occurrence,omitempty"`
	Start      string `json:"start"`
	End        string `json:"end"`
	Note       string `json:"note,omitempty"`
}

// OwnProposal is the new time the owner proposed; Declined: its organiser turned it down.
type OwnProposal struct {
	Occurrence string `json:"occurrence,omitempty"`
	Start      string `json:"start"`
	End        string `json:"end"`
	Declined   bool   `json:"declined,omitempty"`
}

// EventsAnswer is calendar.events' answer: a page of occurrences in the order of their days, a
// day's all-day ones first, then by start.
type EventsAnswer struct {
	Events []Event `json:"events"`
}

// EventAnswer is the answer of calendar.event, calendar.create and calendar.update.
type EventAnswer struct {
	Event Event `json:"event"`
}

// RespondAnswer is calendar.respond's answer: the owner's answer now, and whether a reply goes to
// the organiser.
type RespondAnswer struct {
	ID       string `json:"id"`
	Response string `json:"response"`
	Sent     bool   `json:"sent"`
}

// DeleteAnswer is calendar.delete's answer.
type DeleteAnswer struct {
	ID         string `json:"id"`
	Occurrence string `json:"occurrence,omitempty"`
}

// Conflict is an event whose owner's change met a newer version on the server: Server is the
// event as the server holds it now, Mine the owner's version (the last of the Changes held; none
// for a change of the owner's answer or reminder alone), and Tells how many people applying it
// again tells (a meeting's guests, an invitation's organiser), which calendar.resolve_meeting does.
type Conflict struct {
	ID       string `json:"id"`
	Calendar string `json:"calendar"`
	Account  string `json:"account,omitempty"`
	Changes  int    `json:"changes"`
	Tells    int    `json:"tells"`
	Server   *Event `json:"server"`
	Mine     *Event `json:"mine,omitempty"`
}

// ConflictsAnswer is calendar.conflicts' answer.
type ConflictsAnswer struct {
	Conflicts []Conflict `json:"conflicts"`
}

// SubscriptionAnswer is subscriptions.add's answer: the calendar subscribed to.
type SubscriptionAnswer struct {
	Calendar Calendar `json:"calendar"`
}

// RemovedAnswer is subscriptions.remove's answer.
type RemovedAnswer struct {
	Calendar string `json:"calendar"`
}

// maxAttendees is the most guests an answer carries; the rest are counted. Asked for all of them
// (calendar.event's `attendees` `all`), it carries up to maxAllAttendees.
const (
	maxAttendees    = 50
	maxAllAttendees = 5000
)

// eventTrusted are the fields of an event that are ours. The attendees' response is an answer's
// kind; their role is the server's text.
var eventTrusted = []string{"id", "calendar", "account", "occurrence", "start", "end", "all_day", "series", "status", "show_as",
	"invitation", "response", "editable", "reminder", "attendees_more", "private"}

// calendarTrusted are the fields of a calendar that are ours. The host is the owner's address's,
// which someone else may have written.
var calendarTrusted = []string{"id", "account", "name", "color", "read_only", "default", "subscribed", "failure", "fetched_at", "refused"}

// calendarRow is a calendar as calendar.list gives it; sub is its subscription, nil for an
// account's calendar.
func calendarRow(c model.CalendarInfo, sub *model.CalendarSubscription, refused int) Calendar {
	out := Calendar{ID: c.ID.Wire(), Account: string(c.AccountID), Name: c.Name, Color: fmt.Sprintf("#%06X", c.Color&0xFFFFFF),
		ReadOnly: c.IsReadOnly || sub != nil, Default: c.IsDefault, Subscribed: sub != nil, Refused: refused}
	if sub != nil {
		out.Failure, out.Host = string(sub.Failure), sub.Host
		if sub.NameFromFeed {
			out.Untrusted = []string{"name"}
		}
		if sub.FetchedAt != nil && sub.Failure == "" {
			out.FetchedAt = sub.FetchedAt.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// row is an occurrence as a list shows it, in zone, occurrence its id (occurrenceID); full adds
// its notes and people.
func row(e model.CalendarEvent, zone *time.Location, full bool, occurrence string) Event {
	return rowOf(e, zone, full, occurrence, maxAttendees)
}

// rowOf is row carrying at most limit guests.
func rowOf(e model.CalendarEvent, zone *time.Location, full bool, occurrence string, limit int) Event {
	d := e.Occurrence.Details
	out := Event{ID: e.ID.Wire(), Calendar: e.CalendarID.Wire(), Account: string(e.AccountID), Title: d.Title, Place: d.Place,
		Series: e.IsSeries, Status: text(d.Status), ShowAs: text(d.ShowAs), Invitation: e.IsInvitation, Editable: e.IsEditable,
		Reminder: d.Reminder}
	if e.IsSeries {
		out.Occurrence = occurrence
	}
	if e.OwnResponse != nil {
		out.Response = text(*e.OwnResponse)
	}
	if e.Occurrence.AllDayStart != 0 {
		out.AllDay = true
		first, _ := dayOf(e.Occurrence.AllDayStart)
		last, _ := dayOf(e.Occurrence.AllDayEnd)
		if last.After(first) {
			last = last.AddDate(0, 0, -1)
		}
		out.Start, out.End = first.Format(time.DateOnly), last.Format(time.DateOnly)
	} else {
		out.Start, out.End = e.Occurrence.Start.UTC().Format(time.RFC3339), e.Occurrence.End.UTC().Format(time.RFC3339)
	}
	out.Notes = d.Notes
	out.Join = d.JoinURL
	if !full {
		return out
	}
	out.Private = d.IsPrivate
	if d.Organizer != "" {
		org := Person{Email: d.Organizer}
		for _, a := range d.Attendees {
			if strings.EqualFold(a.Email, d.Organizer) {
				org.Name = a.Name
			}
		}
		out.Organizer = &org
	}
	shown := d.Attendees[:min(len(d.Attendees), limit)]
	for _, a := range shown {
		out.Attendees = append(out.Attendees, Attendee{Name: a.Name, Email: a.Email, Response: text(a.Response), Role: a.Role})
	}
	out.AttendeesMore = len(d.Attendees) - len(shown)
	return out
}

// text is an enum's name as the model writes it.
func text(v interface{ MarshalText() ([]byte, error) }) string {
	b, err := v.MarshalText()
	if err != nil {
		return ""
	}
	return string(b)
}

// dayOf is a yyyymmdd day key as a day.
func dayOf(key int) (time.Time, bool) {
	if key <= 0 {
		return time.Time{}, false
	}
	return time.Date(key/10_000, time.Month(key/100%100), key%100, 0, 0, 0, 0, time.UTC), true
}

// eventID is an event's wire id; text that is none does not resolve.
func eventID(text string) (model.EventID, error) {
	id, err := model.ParseEventID(text)
	if err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not an event's id.", text)
	}
	return id, nil
}

// calendarID is a calendar's wire id; text that is none does not resolve.
func calendarID(text string) (model.CalendarID, error) {
	id, err := model.ParseCalendarID(text)
	if err != nil {
		return 0, commands.Fail(protocol.CodeResolveFailed, "%q is not a calendar's id.", text)
	}
	return id, nil
}

// count is "1 event", "3 events".
func count(n int, what string) string {
	if n == 1 {
		return "1 " + what + "."
	}
	return strconv.Itoa(n) + " " + what + "s."
}

// limits are the sizes with today's for each one left zero.
func (d Deps) limits() Limits {
	l := d.Limits
	for _, v := range []struct {
		to *int
		is int
	}{{&l.DefaultLimit, defaultLimit}, {&l.MaxLimit, maxLimit}, {&l.MaxGuests, maxGuests}} {
		if *v.to <= 0 {
			*v.to = v.is
		}
	}
	return l
}
