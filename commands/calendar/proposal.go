// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Proposals of a new time (RFC 5546 › 3.2.7, 3.2.8) and forwards (› 3.2.2.6): a guest proposes, the
// organiser accepts (the meeting moves, through calendar.update_meeting) or declines, and the owner
// forwards an invitation, or invites people to an event of their own.

// proposalAnswers are the answers a proposal goes with, as Outlook pairs them.
var proposalAnswers = map[string]model.Response{"tentative": model.ResponseTentative, "decline": model.ResponseDeclined}

var guestParam = protocol.Param{Name: "guest", Kind: protocol.KindString, Required: true,
	Help: "The guest whose proposal it is, by address: bo@example.org"}

func proposalSpecs(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.propose", CLIPath: "event propose", Title: "Propose a new time", Group: eventsGroup,
				Summary: "Propose a new time for an invitation, or one occurrence of it, with a tentative answer or a decline. " +
					"The organiser is sent your answer and the proposal.",
				Class: protocol.ClassSend,
				Params: append(eventParams(),
					protocol.Param{Name: "start", Kind: protocol.KindDate, Required: true, Help: "When you propose it starts: '2026-11-27 12:00'"},
					protocol.Param{Name: "end", Kind: protocol.KindDate, Required: true, Help: "When you propose it ends: '2026-11-27 13:00'"},
					protocol.Param{Name: "zone", Kind: protocol.KindString, Help: "The time zone the times are in: Europe/Stockholm; the meeting's when left out"},
					protocol.Param{Name: "answer", Kind: protocol.KindString, Default: "tentative", Choices: []string{"tentative", "decline"},
						Help: "The answer that goes with it: tentative or decline"},
					protocol.Param{Name: "comment", Kind: protocol.KindString, Help: "A note to the organiser with your proposal"}),
				Trusted: []string{"id", "response", "sent"},
			},
			Run:      d.propose,
			Confirm:  d.confirmPropose,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.accept_proposal", CLIPath: "event accept-proposal", Title: "Accept a proposed time", Group: eventsGroup,
				Summary: "Move a meeting you organise, or one occurrence of it, to the time a guest proposed. " +
					"Its guests are sent the update.",
				Class:   protocol.ClassSend,
				Params:  append(eventParams(), guestParam),
				Trusted: detailsTrusted,
			},
			Prepare:  d.prepareAccept,
			Run:      d.acceptProposal,
			Confirm:  d.confirmAccept,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.decline_proposal", CLIPath: "event decline-proposal", Title: "Decline a proposed time", Group: eventsGroup,
				Summary: "Turn down the new time a guest proposed for a meeting you organise. The guest is told where the proposal came by mail.",
				Class:   protocol.ClassSend,
				Params:  append(eventParams(), guestParam),
				Trusted: []string{"id", "response", "sent"},
			},
			Run:      d.declineProposal,
			Confirm:  d.confirmDeclineProposal,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.forward", CLIPath: "event forward", Title: "Forward an event", Group: eventsGroup,
				Summary: "Send an invitation on to people who were not invited (they answer its organiser), " +
					"or invite people to an event of your own.",
				Class: protocol.ClassSend,
				Params: []protocol.Param{idParam,
					{Name: "to", Kind: protocol.KindString, Required: true, Help: "Who to send it to, by address: cy@example.org, dee@example.org"},
					{Name: "comment", Kind: protocol.KindString, Help: "A note that goes with it"}},
				Trusted: detailsTrusted,
			},
			Prepare:  d.prepareForward,
			Run:      d.forward,
			Confirm:  d.confirmForward,
			Accounts: d.eventAccount,
		},
	}
}

// tooLong refuses a note past what an answer keeps.
func tooLong(note string) error {
	if len(note) > model.MaxComment*4 {
		return &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: fmt.Sprintf("The note is too long: at most %d characters.", model.MaxComment), Param: "comment"}
	}
	return nil
}

// proposalOf is the proposal of a new time a propose request makes: its times read in the zone
// given, else the meeting's, the comment its note.
func (d Deps) proposalOf(e model.CalendarEvent, params map[string]string) (model.EventProposal, error) {
	if err := tooLong(params["comment"]); err != nil {
		return model.EventProposal{}, err
	}
	zoneName, loc, err := d.eventZone(params, &e.Occurrence.Details.Start)
	if err != nil {
		return model.EventProposal{}, err
	}
	start, err := d.when(params["start"], loc)
	if err != nil {
		return model.EventProposal{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The start is not a time.", Param: "start"}
	}
	end, err := d.when(params["end"], loc)
	if err != nil {
		return model.EventProposal{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The end is not a time.", Param: "end"}
	}
	from, to, err := d.times(span{start: start, end: end}, zoneName)
	if err != nil {
		return model.EventProposal{}, err
	}
	return model.EventProposal{Start: from, End: to, Note: params["comment"]}, nil
}

func (d Deps) propose(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	e, scope, err := d.target(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if !e.IsInvitation {
		return commands.Result{}, commands.Fail(CodeNotEditable, "Only an invitation takes a proposal; this meeting is yours to change.")
	}
	response, ok := proposalAnswers[req.Params["answer"]]
	if !ok {
		response = model.ResponseTentative
	}
	proposal, err := d.proposalOf(e, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.Propose(ctx, e.ID, scope, response, proposal, "", req.DraftsOnly); err != nil {
		if errors.Is(err, davsync.ErrNotEditable) {
			return commands.Result{}, commands.Fail(CodeNotEditable,
				"The organiser does not take proposals of a new time for this meeting, or the time is not one.")
		}
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	return commands.Result{Payload: RespondAnswer{ID: e.ID.Wire(), Response: text(response), Sent: true},
		Answer: "Proposed a new time; the organiser is sent your answer and the proposal."}, nil
}

// confirmPropose is the question a proposal asks: the meeting by its title, the time proposed,
// the answer that goes with it and the organiser it goes to.
func (d Deps) confirmPropose(req commands.Request) protocol.Ask {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	e, _, err := d.target(ctx, req.Params)
	if err != nil {
		return protocol.Ask{Text: "Propose a new time?"}
	}
	proposal, err := d.proposalOf(e, req.Params)
	if err != nil {
		return protocol.Ask{Text: "Propose a new time?"}
	}
	zone := d.DAV.Zone()
	start, end := eventTimes(model.EventDetails{Start: proposal.Start, End: proposal.End}, zone)
	answerWord := "a tentative answer"
	if req.Params["answer"] == "decline" {
		answerWord = "a decline"
	}
	details := e.Occurrence.Details
	text := fmt.Sprintf("Propose %s for %s, with %s?", spoken(start, end, zone, d.DAV.Now()), strconv.Quote(details.Title), answerWord)
	if details.Organizer != "" {
		text += " It goes to " + strconv.Quote(details.Organizer) + "."
	}
	b, _ := json.Marshal(map[string]any{"title": details.Title, "start": start, "end": end, "organizer": details.Organizer})
	return protocol.Ask{Text: text, Report: b}
}

// guestProposal is the meeting a proposal request names and the guest's current proposal for it.
func (d Deps) guestProposal(ctx context.Context, params map[string]string) (model.CalendarEvent, model.EditScope, davsync.Proposal, error) {
	e, scope, err := d.target(ctx, params)
	if err != nil {
		return model.CalendarEvent{}, model.EditScope{}, davsync.Proposal{}, err
	}
	p, err := d.DAV.Proposal(ctx, e.ID, params["guest"], scope)
	if errors.Is(err, davsync.ErrNotFound) {
		return model.CalendarEvent{}, model.EditScope{}, davsync.Proposal{},
			&commands.Failure{Code: protocol.CodeNotFound, Msg: "That guest has no proposal for it now.", Param: "guest"}
	}
	if err != nil {
		return model.CalendarEvent{}, model.EditScope{}, davsync.Proposal{}, failure(err)
	}
	return e, scope, p, nil
}

// acceptParams are the meeting change accepting a proposal makes: the meeting (or the proposal's
// occurrence) moved to its times, written in UTC (days as days).
func (d Deps) acceptParams(ctx context.Context, params map[string]string) (map[string]string, davsync.Proposal, error) {
	_, _, p, err := d.guestProposal(ctx, params)
	if err != nil {
		return nil, davsync.Proposal{}, err
	}
	out := maps.Clone(params)
	delete(out, "guest")
	out["start"], out["end"] = eventTimes(model.EventDetails{Start: p.Start, End: p.End}, d.DAV.Zone())
	return out, p, nil
}

func (d Deps) prepareAccept(ctx context.Context, req commands.Request) (any, error) {
	params, _, err := d.acceptParams(ctx, req.Params)
	if err != nil {
		return nil, err
	}
	return d.meetingChange(ctx, meetingUpdate, params)
}

func (d Deps) acceptProposal(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	params, p, err := d.acceptParams(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	id, err := eventID(params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	moved := req
	moved.Params = params
	res, err := d.runMeeting(meetingUpdate)(ctx, moved, sink)
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.SettleProposal(ctx, id, p.Guest, p.Scope); err != nil && !errors.Is(err, davsync.ErrNotFound) {
		return commands.Result{}, failure(err)
	}
	e, err := d.DAV.Event(ctx, id, p.Scope.Occurrence)
	if err != nil {
		return res, nil
	}
	out := rowOf(e, d.DAV.Zone(), true, d.tokens().of(ctx, e), maxAttendees)
	if err := d.details(ctx, &out, e); err != nil {
		return commands.Result{}, err
	}
	res.Payload = EventAnswer{Event: out}
	return res, nil
}

func (d Deps) confirmAccept(req commands.Request) protocol.Ask {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	params, _, err := d.acceptParams(ctx, req.Params)
	if err != nil {
		return protocol.Ask{Text: "Move the meeting to the proposed time?"}
	}
	moved := req
	moved.Params = params
	return d.confirmMeeting(meetingUpdate)(moved)
}

func (d Deps) declineProposal(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if req.DraftsOnly {
		return commands.Result{}, commands.Fail(protocol.CodeRefused,
			"You let agents only write drafts, and declining a proposal mails the guest, so nothing is done.")
	}
	e, scope, p, err := d.guestProposal(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.DeclineProposal(ctx, e.ID, p.Guest, scope); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	said := "Declined the proposed time; " + strconv.Quote(p.Guest) + " is told."
	if !p.ByMail {
		said = "Declined the proposed time."
	}
	return commands.Result{Payload: RespondAnswer{ID: e.ID.Wire(), Response: "declined", Sent: p.ByMail}, Answer: said}, nil
}

func (d Deps) confirmDeclineProposal(req commands.Request) protocol.Ask {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	e, _, p, err := d.guestProposal(ctx, req.Params)
	if err != nil {
		return protocol.Ask{Text: "Decline a proposed time?"}
	}
	text := fmt.Sprintf("Decline the time %s proposed for %s?", strconv.Quote(p.Guest), strconv.Quote(e.Occurrence.Details.Title))
	b, _ := json.Marshal(map[string]any{"title": e.Occurrence.Details.Title, "guest": p.Guest, "mailed": p.ByMail})
	return protocol.Ask{Text: text, Report: b}
}

// forwardPlan is what a forward does: mail someone else's invitation on to the people, or (own)
// invite them to the owner's own event through the meeting change.
type forwardPlan struct {
	event   model.CalendarEvent
	to      []string
	own     bool
	meeting meetingChange
}

// planForward works out a forward: the recipients checked as addresses; for the owner's own
// event, the meeting change that invites them.
func (d Deps) planForward(ctx context.Context, params map[string]string) (forwardPlan, error) {
	e, _, err := d.target(ctx, map[string]string{"id": params["id"]})
	if err != nil {
		return forwardPlan{}, err
	}
	people, err := addresses(params["to"], "", d.limits().MaxGuests)
	if err != nil || len(people) == 0 {
		return forwardPlan{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Name who to send it to by address: cy@example.org.", Param: "to"}
	}
	if err := tooLong(params["comment"]); err != nil {
		return forwardPlan{}, err
	}
	if e.IsCancelled {
		return forwardPlan{}, commands.Fail(CodeNotEditable, "The meeting is cancelled, so it is not forwarded.")
	}
	plan := forwardPlan{event: e}
	for _, p := range people {
		plan.to = append(plan.to, p.Email)
	}
	if e.IsInvitation {
		return plan, nil
	}
	plan.own = true
	if model.EditComment(params["comment"]) != "" {
		mails, err := d.DAV.MailsInvitations(ctx, e.AccountID)
		if err != nil {
			return forwardPlan{}, failure(err)
		}
		if !mails {
			return forwardPlan{}, &commands.Failure{Code: protocol.CodeInvalidInput, Param: "comment",
				Msg: "The server sends this meeting's invitations, so a note can't go with them. Forward it without one."}
		}
	}
	plan.meeting, err = d.meetingChange(ctx, meetingUpdate, map[string]string{"id": params["id"], "invite": strings.Join(plan.to, ", ")})
	return plan, err
}

func (d Deps) prepareForward(ctx context.Context, req commands.Request) (any, error) {
	return d.planForward(ctx, req.Params)
}

func (d Deps) forward(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if req.DraftsOnly {
		return commands.Result{}, commands.Fail(protocol.CodeRefused,
			"You let agents only write drafts, and a forward is sent at once, so nothing is done.")
	}
	plan, ok := req.Prepared.(forwardPlan)
	if !ok {
		var err error
		if plan, err = d.planForward(ctx, req.Params); err != nil {
			return commands.Result{}, err
		}
	}
	if !plan.own {
		e := plan.event
		if err := d.DAV.Forward(ctx, e.ID, plan.to, req.Params["comment"]); err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(e.AccountID)
		return d.answerEvent(ctx, e.ID, nil, saying("Forwarded the invitation to "+listed(plan.to)+"; they answer its organiser."))
	}
	m := plan.meeting
	if err := d.DAV.UpdateEventWithNote(ctx, m.event.ID, m.details, m.rule, m.scope, req.Params["comment"]); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(m.account)
	return d.answerEvent(ctx, m.event.ID, nil, saying("Invited "+listed(plan.to)+" to "+quoted(m.details.Title)+"."))
}

func (d Deps) confirmForward(req commands.Request) protocol.Ask {
	plan, ok := req.Prepared.(forwardPlan)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
		defer cancel()
		var err error
		if plan, err = d.planForward(ctx, req.Params); err != nil {
			return protocol.Ask{Text: "Forward an event?"}
		}
	}
	title := plan.event.Occurrence.Details.Title
	text := fmt.Sprintf("Forward %s to %s?", strconv.Quote(title), listed(plan.to))
	if plan.own {
		text = fmt.Sprintf("Invite %s to %s? They are sent the invitation.", listed(plan.to), strconv.Quote(title))
	}
	b, _ := json.Marshal(map[string]any{"title": title, "to": plan.to, "own": plan.own})
	return protocol.Ask{Text: text, Report: b}
}

// seriesZones are the zones the event's calendar object defines, which its occurrences are named in.
func (d Deps) seriesZones(ctx context.Context, id model.EventID) map[string]model.ZoneRules {
	if series, err := d.DAV.Series(ctx, id); err == nil {
		return series.Zones
	}
	return nil
}

// proposalRows are the event's guests' proposals as the details give them.
func (d Deps) proposalRows(ctx context.Context, e model.CalendarEvent) ([]Proposal, error) {
	all, err := d.DAV.Proposals(ctx, e.ID)
	if err != nil {
		return nil, failure(err)
	}
	zones := d.seriesZones(ctx, e.ID)
	zone := d.DAV.Zone()
	out := make([]Proposal, 0, len(all))
	for _, p := range all {
		row := Proposal{Guest: p.Guest, Note: p.Note}
		row.Start, row.End = eventTimes(model.EventDetails{Start: p.Start, End: p.End}, zone)
		if p.Scope.Occurrence != nil {
			row.Occurrence = model.OccurrenceToken(*p.Scope.Occurrence, zone, zones)
		}
		out = append(out, row)
	}
	return out, nil
}

// proposalDetails fills in the details' proposals and what the owner can do with them and with a
// forward; writable is whether the event's calendar is the account's and not read-only.
func (d Deps) proposalDetails(ctx context.Context, out *Event, e model.CalendarEvent, writable bool) error {
	details := e.Occurrence.Details
	out.CanPropose = out.CanAnswer && !details.NoProposals
	if e.IsInvitation {
		p, ok, err := d.DAV.OwnProposal(ctx, e.ID)
		if err != nil {
			return failure(err)
		}
		if ok {
			zone := d.DAV.Zone()
			own := OwnProposal{Declined: p.Declined}
			own.Start, own.End = eventTimes(model.EventDetails{Start: p.Start, End: p.End}, zone)
			if p.Scope.Occurrence != nil {
				own.Occurrence = model.OccurrenceToken(*p.Scope.Occurrence, zone, d.seriesZones(ctx, e.ID))
			}
			out.OwnProposal = &own
		}
		out.CanForward = !e.IsCancelled && details.Organizer != ""
		out.ForwardNote = out.CanForward
		return nil
	}
	if !writable || e.IsCancelled || !e.IsEditable {
		return nil
	}
	out.CanForward = true
	mails, err := d.DAV.MailsInvitations(ctx, e.AccountID)
	if err != nil {
		return failure(err)
	}
	out.ForwardNote = mails
	if len(details.Attendees) == 0 {
		return nil
	}
	rows, err := d.proposalRows(ctx, e)
	if err != nil {
		return err
	}
	if out.Occurrence != "" {
		// An occurrence's details: its own proposals and the whole series', not another occurrence's.
		rows = slices.DeleteFunc(rows, func(p Proposal) bool { return p.Occurrence != "" && p.Occurrence != out.Occurrence })
	}
	if len(rows) > 0 {
		out.Proposals = rows
	}
	return nil
}
