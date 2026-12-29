// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Reply is who answered a meeting by mail (a REPLY), and how; the address is the sender's text.
type Reply struct {
	Email    string `json:"email"`
	Response string `json:"response"`
}

// Invitation is the invitation a message carries, as an app's meeting card shows it: its method,
// the meeting as the calendar holds it now, and what the owner can do with it.
type Invitation struct {
	// Method is request, add, cancel, reply, counter (a guest's proposal of a new time) or
	// declinecounter (the organiser turned the owner's proposal down).
	Method string `json:"method"`
	// Shown: the message changed the calendar (or is a reply to the owner's own meeting from one of
	// its guests); else it is an ordinary message, and no card is shown.
	Shown bool `json:"shown,omitempty"`
	// Outdated: a newer version of the meeting came since this message.
	Outdated bool `json:"outdated,omitempty"`
	// Update: a later version of a meeting the calendar held; TimeMoved says whether its time
	// moved, when that is known.
	Update    bool  `json:"update,omitempty"`
	TimeMoved *bool `json:"time_moved,omitempty"`
	// Reply is, for a reply, who answered and how; for a counter, who proposed (and the answer
	// that came with it); for a declinecounter, the organiser who declined.
	Reply *Reply `json:"reply,omitempty"`
	// Proposal is, for a counter, the guest's proposal while it is current (not replaced, accepted,
	// declined or made stale by a newer version of the meeting): calendar.accept_proposal and
	// calendar.decline_proposal take it. Left out when it is no longer current.
	Proposal *Proposal `json:"proposal,omitempty"`
	// ForwardedBy is, for a request one of the meeting's guests passed on, that guest's address.
	ForwardedBy string `json:"forwarded_by,omitempty"`
	// Title is the meeting's title as the message gave it, for when the calendar holds it no more.
	Title string `json:"title,omitempty"`
	// Event is the occurrence the message is about, as calendar.event gives it; none when the
	// calendar no longer holds it. ForOccurrence: the message is about that one occurrence of a
	// series, so an answer asks whether it is for it or the whole series.
	Event         *Event `json:"event,omitempty"`
	ForOccurrence bool   `json:"for_occurrence,omitempty"`
	// Zone is the zone the meeting's start is written in (the calendar object's text), and
	// ZoneOffset that zone's offset from UTC at the start in seconds; both left out for a floating,
	// UTC or all-day time.
	Zone       string `json:"zone,omitempty"`
	ZoneOffset *int   `json:"zone_offset,omitempty"`
	// CanAnswer: Accept, Tentative and Decline (calendar.respond) are for the owner;
	// CanRemove: the cancelled meeting can be taken out of the calendar (calendar.remove_cancelled);
	// CanWithholdReply: an answer can go without a reply (calendar.respond's send no).
	CanAnswer        bool `json:"can_answer,omitempty"`
	CanRemove        bool `json:"can_remove,omitempty"`
	CanWithholdReply bool `json:"can_withhold_reply,omitempty"`
	// ReplyFailed: the server took the owner's answer, but its reply mail could not be queued
	// (calendar.retry_reply sends it); ReplySentByServer: the owner chose no reply and the server
	// sent one anyway.
	ReplyFailed       bool `json:"reply_failed,omitempty"`
	ReplySentByServer bool `json:"reply_sent_by_server,omitempty"`
	// WaitsForCalendar: an invitation whose meeting the calendar does not hold yet, so there is
	// nothing to answer yet; it is taken again after the account's calendars sync.
	WaitsForCalendar bool `json:"waits_for_calendar,omitempty"`
}

// InvitationAnswer is calendar.invitation's answer.
type InvitationAnswer struct {
	Invitation Invitation `json:"invitation"`
}

// invitationTrusted are an invitation's fields that are ours, beside an event's.
var invitationTrusted = append([]string{"method", "shown", "outdated", "update", "time_moved", "for_occurrence",
	"zone_offset", "can_answer", "can_remove", "can_withhold_reply", "reply_failed", "reply_sent_by_server", "waits_for_calendar"}, eventTrusted...)

// Invitations is the commands of an invitation in a message: reading it for its card, taking a
// cancelled meeting out of the calendar and sending a reply that failed again.
func Invitations(d Deps) []commands.Spec {
	event := []protocol.Param{idParam}
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.invitation", Title: "Read a message's invitation", Group: eventsGroup,
				Summary: "Read the invitation a message carries: the meeting as your calendar has it, and what you can do with it.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "message", Kind: protocol.KindID, Required: true, Positional: 1,
					Help: "The message's id, as the list of mail shows it"}},
				Trusted: invitationTrusted,
			},
			Run: d.invitation,
		},
		{
			Command: protocol.Command{
				Name: "calendar.remove_cancelled", CLIPath: "event remove", Title: "Remove a cancelled meeting", Group: eventsGroup,
				Summary: "Take a meeting its organiser cancelled out of your calendar.",
				Class:   protocol.ClassDelete, Destructive: true, Params: event, Trusted: []string{"id"},
			},
			Run:      d.removeCancelled,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.retry_reply", CLIPath: "event resend", Title: "Send a failed reply again", Group: eventsGroup,
				Summary: "Send your answer to an invitation again, when it could not be sent.",
				Class:   protocol.ClassSend, Params: event, Trusted: []string{"id"},
			},
			Run:      d.retryReply,
			Accounts: d.eventAccount,
		},
	}
}

func (d Deps) invitation(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	message, err := model.ParseMessageID(req.Params["message"])
	if err != nil {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "%q is not a message's id.", req.Params["message"])
	}
	state, ok, err := d.DAV.Invitation(ctx, message)
	if err == nil && !ok && d.Invitations != nil {
		// No record: the message may only not have been taken yet (its body not fetched, or held
		// from before the sync marked it). At best: a body that cannot be had leaves the answer.
		if d.Invitations.TakeInvitation(ctx, message) == nil {
			state, ok, err = d.DAV.Invitation(ctx, message)
		}
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if !ok {
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "The message carries no invitation.")
	}
	inv := Invitation{Method: strings.ToLower(string(state.Method)), Outdated: state.IsOutdated, Update: state.IsUpdate,
		TimeMoved: state.TimeMoved, Title: state.Title, WaitsForCalendar: state.WaitsForCalendar, ForwardedBy: state.ForwardedBy}
	if r := state.Reply; r != nil {
		inv.Reply = &Reply{Email: r.Email, Response: text(r.Response)}
	}
	inv.Shown = state.WasApplied
	if e := state.Event; e != nil {
		if err := d.fillEvent(ctx, &inv, state, *e); err != nil {
			return commands.Result{}, err
		}
	} else if state.Method != model.MethodRequest && state.Method != model.MethodAdd && state.Method != model.MethodCancel {
		inv.Shown = false
	}
	said := map[model.InvitationMethod]string{model.MethodCancel: "The meeting is cancelled.", model.MethodReply: "A guest answered your meeting.",
		model.MethodCounter:        "A guest proposed a new time for your meeting.",
		model.MethodDeclineCounter: "The organiser declined the time you proposed."}[state.Method]
	if said == "" {
		said = "An invitation."
	}
	if inv.WaitsForCalendar {
		said = "An invitation. The meeting is not in your calendar yet, so it cannot be answered yet."
	}
	return commands.Result{Payload: InvitationAnswer{Invitation: inv}, Answer: said}, nil
}

// fillEvent is what the card shows of the meeting the calendar holds, and what the owner can do.
func (d Deps) fillEvent(ctx context.Context, inv *Invitation, state model.InvitationState, e model.CalendarEvent) error {
	zone := d.DAV.Zone()
	row := row(e, zone, true, d.tokens().of(ctx, e))
	inv.Event = &row
	inv.ForOccurrence = state.RecurrenceID != nil && e.IsSeries
	inv.ReplyFailed, inv.ReplySentByServer = e.ReplyFailed, e.ReplySentByServer
	details := e.Occurrence.Details
	switch state.Method {
	case model.MethodReply, model.MethodCounter:
		// A reply or a proposal is shown only from a guest of a meeting the account organises.
		own, err := d.DAV.AccountAddresses(ctx, e.AccountID)
		inv.Shown = err == nil && state.Reply != nil && model.IsOrganizer(details, own) && hasAttendee(details, state.Reply.Email)
		if inv.Shown && state.Method == model.MethodCounter {
			if err := d.currentProposal(ctx, inv, state, e); err != nil {
				return err
			}
		}
	case model.MethodDeclineCounter:
		// The organiser's refusal is shown only from the organiser of a meeting the owner is invited to.
		inv.Shown = state.Reply != nil && e.IsInvitation && strings.EqualFold(state.Reply.Email, details.Organizer)
	}
	if start := details.Start; start.Kind == model.TimeZoned {
		inv.Zone = start.Zone
		offset := zoneOffset(ctx, d, e)
		inv.ZoneOffset = offset
	}
	writable := false
	if c, err := d.DAV.Calendar(ctx, e.CalendarID); err == nil {
		writable = !c.IsReadOnly && c.AccountID != ""
	}
	current := inv.Shown && !state.IsOutdated && writable
	switch state.Method {
	case model.MethodRequest, model.MethodAdd:
		inv.CanAnswer = current && e.IsInvitation && !e.IsCancelled
	case model.MethodCancel:
		inv.CanRemove = current && e.IsCancelled && !e.IsEditable
	}
	if inv.CanAnswer {
		withholdable, err := d.DAV.CanWithholdReply(ctx, e)
		if err != nil {
			return failure(err)
		}
		inv.CanWithholdReply = withholdable
		// The card offers what the details offer: a new time and a forward.
		offers := Event{CanAnswer: true}
		if err := d.proposalDetails(ctx, &offers, e, writable); err != nil {
			return err
		}
		row.CanPropose, row.CanForward, row.ForwardNote, row.OwnProposal = offers.CanPropose, offers.CanForward, offers.ForwardNote, offers.OwnProposal
	}
	return nil
}

// currentProposal is the counter's proposal on the card while it is the guest's current one for
// the occurrence the message names.
func (d Deps) currentProposal(ctx context.Context, inv *Invitation, state model.InvitationState, e model.CalendarEvent) error {
	rows, err := d.proposalRows(ctx, e)
	if err != nil {
		return err
	}
	token := ""
	if state.RecurrenceID != nil && e.IsSeries {
		token = d.tokens().of(ctx, e)
	}
	for _, p := range rows {
		if strings.EqualFold(p.Guest, state.Reply.Email) && p.Occurrence == token {
			inv.Proposal = &p
			return nil
		}
	}
	return nil
}

// zoneOffset is the offset from UTC, in seconds, of the zone the meeting's start is written in,
// at its start: the system's zone database's for a zone it knows, else the one its own VTIMEZONE
// gives; nil when neither says.
func zoneOffset(ctx context.Context, d Deps, e model.CalendarEvent) *int {
	start := e.Occurrence.Start
	if loc, err := time.LoadLocation(e.Occurrence.Details.Start.Zone); err == nil {
		_, offset := start.In(loc).Zone()
		return &offset
	}
	series, err := d.DAV.Series(ctx, e.ID)
	if err != nil {
		return nil
	}
	t := e.Occurrence.Details.Start
	at, ok := t.Instant(d.DAV.Zone(), series.Zones)
	if !ok {
		return nil
	}
	w := t.Wall
	wall := time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC)
	offset := int(wall.Sub(at) / time.Second)
	if offset < -18*3600 || offset > 18*3600 {
		return nil
	}
	return &offset
}

func hasAttendee(d model.EventDetails, email string) bool {
	for _, a := range d.Attendees {
		if strings.EqualFold(a.Email, email) {
			return true
		}
	}
	return false
}

// IDAnswer is the answer of calendar.remove_cancelled and calendar.retry_reply: the event.
type IDAnswer struct {
	ID string `json:"id"`
}

func (d Deps) removeCancelled(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	e, err := d.DAV.Event(ctx, id, nil)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.RemoveCancelled(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: "Took the cancelled meeting out of your calendar."}, nil
}

func (d Deps) retryReply(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	e, err := d.DAV.Event(ctx, id, nil)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.RetryReply(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: "Your answer is sent again."}, nil
}
