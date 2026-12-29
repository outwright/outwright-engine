// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// EventStatus is an event's STATUS; the zero value is confirmed.
type EventStatus int

// The statuses.
const (
	StatusConfirmed EventStatus = iota
	StatusTentative
	StatusCancelled
)

// ShowAs is how the event shows the owner's time to others: TRANSP (RFC 5545 › 3.8.2.7) holds
// busy or free, and the X-MICROSOFT-CDO-BUSYSTATUS property, where present, tentative and away
// too. The zero value is busy.
type ShowAs int

// The ways of showing time.
const (
	ShowAsBusy ShowAs = iota
	ShowAsFree
	ShowAsTentative
	ShowAsAway
)

// Response is an attendee's PARTSTAT; the zero value is needs-action.
type Response int

// The answers.
const (
	ResponseNeedsAction Response = iota
	ResponseAccepted
	ResponseTentative
	ResponseDeclined
	ResponseDelegated
)

var (
	statusNames   = []string{"confirmed", "tentative", "cancelled"}
	showAsNames   = []string{"busy", "free", "tentative", "away"}
	responseNames = []string{"needsAction", "accepted", "tentative", "declined", "delegated"}
)

func enumText(names []string, i int) ([]byte, error) {
	if i < 0 || i >= len(names) {
		return nil, fmt.Errorf("model: no name for %d", i)
	}
	return []byte(names[i]), nil
}

func enumValue(names []string, b []byte) (int, error) {
	for i, n := range names {
		if n == string(b) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("model: unknown value %q", b)
}

func (s EventStatus) MarshalText() ([]byte, error) { return enumText(statusNames, int(s)) }
func (s *EventStatus) UnmarshalText(b []byte) error {
	v, err := enumValue(statusNames, b)
	*s = EventStatus(v)
	return err
}
func (s ShowAs) MarshalText() ([]byte, error) { return enumText(showAsNames, int(s)) }
func (s *ShowAs) UnmarshalText(b []byte) error {
	v, err := enumValue(showAsNames, b)
	*s = ShowAs(v)
	return err
}
func (r Response) MarshalText() ([]byte, error) { return enumText(responseNames, int(r)) }
func (r *Response) UnmarshalText(b []byte) error {
	v, err := enumValue(responseNames, b)
	*r = Response(v)
	return err
}

// Attendee is one ATTENDEE.
type Attendee struct {
	Email string `json:"email"`
	// Name is CN.
	Name     string   `json:"name,omitempty"`
	Response Response `json:"response"`
	// Role is ROLE; empty means REQ-PARTICIPANT.
	Role string `json:"role,omitempty"`
	RSVP bool   `json:"rsvp,omitempty"`
}

// EventDetails is what one event (the series event or one overridden occurrence) says.
type EventDetails struct {
	Title string    `json:"title"`
	Place string    `json:"place,omitempty"`
	Notes string    `json:"notes,omitempty"`
	Start EventTime `json:"start"`
	End   EventTime `json:"end"`
	// Reminder is minutes before the start; nil for none.
	Reminder  *int       `json:"reminder,omitempty"`
	Attendees []Attendee `json:"attendees,omitempty"`
	// Organizer is the organizer's email; empty for none.
	Organizer string      `json:"organizer,omitempty"`
	Status    EventStatus `json:"status"`
	ShowAs    ShowAs      `json:"showAs"`
	// IsPrivate is CLASS:PRIVATE (or CONFIDENTIAL): others who can see the calendar see only that
	// the time is taken.
	IsPrivate bool `json:"isPrivate,omitempty"`
	// Sequence is SEQUENCE, 0 when absent.
	Sequence int `json:"sequence"`
	// JoinURL is the link that joins the event's online meeting, from its structured data
	// (CONFERENCE, a provider's own property, Graph's onlineMeeting); "" for none. Read only:
	// the owner never writes it.
	JoinURL string `json:"joinUrl,omitempty"`
	// NoProposals: the organiser forbids proposals of a new time (Outlook's
	// X-MICROSOFT-DISALLOW-COUNTER, Graph's allowNewTimeProposals false). Read only.
	NoProposals bool `json:"noProposals,omitempty"`
	// Proposals are the guests' proposals of a new time as the server holds them (Graph's
	// attendees' proposedNewTime); a proposal by mail is kept by the store instead. Read only.
	Proposals []GuestProposal `json:"proposals,omitempty"`
}

// EventProposal is a proposed new time for an event or one occurrence, with a note (RFC 5546 ›
// 3.2.7, a COUNTER; Graph's proposedNewTime).
type EventProposal struct {
	Start EventTime `json:"start"`
	End   EventTime `json:"end"`
	Note  string    `json:"note,omitempty"`
}

// GuestProposal is one guest's proposal.
type GuestProposal struct {
	Guest string `json:"guest"`
	EventProposal
}

// Following is a range's (RANGE=THISANDFUTURE) details after the series event changed from old
// to next: each title, place, notes, reminder, people, show as and privacy the series changed
// and the range had as the series did is the series' new one; what the range changed on purpose
// stays. The store and the writer both ask it, so the server gets what the phone shows.
func (d EventDetails) Following(old, next EventDetails) EventDetails {
	out := d
	takeField(&out.Title, d.Title, old.Title, next.Title, eq)
	takeField(&out.Place, d.Place, old.Place, next.Place, eq)
	takeField(&out.Notes, d.Notes, old.Notes, next.Notes, eq)
	takeField(&out.Reminder, d.Reminder, old.Reminder, next.Reminder, sameReminder)
	takeField(&out.Attendees, d.Attendees, old.Attendees, next.Attendees, slices.Equal[[]Attendee])
	takeField(&out.ShowAs, d.ShowAs, old.ShowAs, next.ShowAs, eq)
	takeField(&out.IsPrivate, d.IsPrivate, old.IsPrivate, next.IsPrivate, eq)
	takeField(&out.JoinURL, d.JoinURL, old.JoinURL, next.JoinURL, eq)
	takeField(&out.NoProposals, d.NoProposals, old.NoProposals, next.NoProposals, eq)
	return out
}

// takeField sets dst to next when the series changed the field (old to next) and own had it as
// the series did.
func takeField[T any](dst *T, own, old, next T, equal func(T, T) bool) {
	if !equal(old, next) && equal(own, old) {
		*dst = next
	}
}

func eq[T comparable](a, b T) bool { return a == b }

func sameReminder(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// The one rule for who owns an event; the store, the mapping and the views all ask it.

// IsOrganizer: the event has no organizer, or one of the account's addresses (own) organizes it.
func IsOrganizer(d EventDetails, own []string) bool {
	return d.Organizer == "" || isOwnAddress(d.Organizer, own)
}

// isOwnAddress is whether email is one of own, without case.
func isOwnAddress(email string, own []string) bool {
	for _, o := range own {
		if strings.EqualFold(email, o) {
			return true
		}
	}
	return false
}

// OwnAttendee is the attendee line that is the account's own: of the account's addresses (own)
// the first that is invited, so an invitation to two of them is one own attendee.
func OwnAttendee(d EventDetails, own []string) (Attendee, bool) {
	for _, o := range own {
		for _, a := range d.Attendees {
			if strings.EqualFold(a.Email, o) {
				return a, true
			}
		}
	}
	return Attendee{}, false
}

// IsTentative: the event says so, the account answered tentatively, or the account was invited
// by someone else and has not answered yet.
func IsTentative(d EventDetails, own []string) bool {
	me, ok := OwnAttendee(d, own)
	return d.Status == StatusTentative || (ok && me.Response == ResponseTentative) ||
		(ok && me.Response == ResponseNeedsAction && !IsOrganizer(d, own))
}

// IsInvitation: someone else organizes it and the account is one of its attendees, so the owner
// may answer it and keep an own reminder, nothing else.
func IsInvitation(d EventDetails, own []string) bool {
	_, ok := OwnAttendee(d, own)
	return !IsOrganizer(d, own) && ok
}

// Answering is the details with the account's own answer set (its RSVP request answered), on
// its own attendee line (OwnAttendee); unchanged when the account is not an attendee.
func Answering(d EventDetails, response Response, own []string) EventDetails {
	out := d
	out.Attendees = append([]Attendee(nil), d.Attendees...)
	me, ok := OwnAttendee(d, own)
	if !ok {
		return out
	}
	for i := range out.Attendees {
		if strings.EqualFold(out.Attendees[i].Email, me.Email) {
			out.Attendees[i].Response = response
			out.Attendees[i].RSVP = false
		}
	}
	return out
}

// EventOverride is one overridden occurrence: a VEVENT with a RECURRENCE-ID.
type EventOverride struct {
	RecurrenceID EventTime    `json:"recurrenceID"`
	Details      EventDetails `json:"details"`
	// ThisAndFuture is RANGE=THISANDFUTURE: the override also moves and rewrites every later
	// occurrence of the series.
	ThisAndFuture bool `json:"thisAndFuture,omitempty"`
}

// UnmarshalJSON reads an override saved without a range, or with an unreadable one, as an
// override of its own occurrence.
func (o *EventOverride) UnmarshalJSON(b []byte) error {
	var read struct {
		RecurrenceID EventTime       `json:"recurrenceID"`
		Details      EventDetails    `json:"details"`
		Range        json.RawMessage `json:"thisAndFuture"`
	}
	if err := json.Unmarshal(b, &read); err != nil {
		return err
	}
	var ranged bool
	if json.Unmarshal(read.Range, &ranged) != nil {
		ranged = false
	}
	*o = EventOverride{RecurrenceID: read.RecurrenceID, Details: read.Details, ThisAndFuture: ranged}
	return nil
}

// EventSeries is a recurring event (or a single one) as its calendar object holds it.
type EventSeries struct {
	UID string `json:"uid"`
	// Base is the VEVENT without RECURRENCE-ID; nil when only overridden occurrences were shared
	// (an invitation to one occurrence).
	Base      *EventDetails   `json:"base,omitempty"`
	Rule      *RecurrenceRule `json:"rule,omitempty"`
	RDates    []EventTime     `json:"rdates,omitempty"`
	ExDates   []EventTime     `json:"exdates,omitempty"`
	Overrides []EventOverride `json:"overrides,omitempty"`
	// Zones is the calendar object's VTIMEZONEs by TZID.
	Zones map[string]ZoneRules `json:"zones,omitempty"`
}

// Occurrence is one occurrence of a series inside a window.
type Occurrence struct {
	// RecurrenceID is nil for an event that does not recur.
	RecurrenceID *EventTime `json:"recurrenceID,omitempty"`
	// Details is the series event's details, or the override's; Start and End are this
	// occurrence's own times.
	Details EventDetails `json:"details"`
	Start   time.Time    `json:"start"`
	End     time.Time    `json:"end"`
	// AllDayStart and AllDayEnd are yyyymmdd for an all-day occurrence, the end exclusive; zero
	// for a timed one.
	AllDayStart int `json:"allDayStart,omitempty"`
	AllDayEnd   int `json:"allDayEnd,omitempty"`
}
