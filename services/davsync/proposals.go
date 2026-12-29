// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/store"
)

// Proposals of a new time and forwards (RFC 5546 › 3.2.7, 3.2.8, 3.2.2.6), as the owner asks.

// Propose answers an invitation, the whole event or one occurrence, with a proposal of a new
// time: tentative or declined, the reply always sent (the proposal is for the organiser), the
// COUNTER mailed beside it. ErrNotEditable for the owner's own meeting, an invitation whose
// organiser forbids proposals, another answer, or a time that is not one; withhold (the drafts
// rule) is ErrWouldSend.
func (s *Service) Propose(ctx context.Context, id model.EventID, scope model.EditScope, response model.Response,
	proposal model.EventProposal, comment string, withhold bool) error {
	ctx = ownersOwn(ctx)
	e, err := s.Event(ctx, id, scope.Occurrence)
	if err != nil {
		return err
	}
	a, err := s.cfg.Store.Account(ctx, e.AccountID)
	if err != nil {
		return requestErr(err)
	}
	d := e.Occurrence.Details
	if d.NoProposals || d.Organizer == "" || model.IsOrganizer(d, a.OwnEmails()) ||
		(response != model.ResponseTentative && response != model.ResponseDeclined) ||
		!calendar.Proposable(proposal.Start, proposal.End, s.cfg.Zone()) {
		return ErrNotEditable
	}
	if withhold {
		return ErrWouldSend
	}
	return requestErr(s.telling(ctx, &e.AccountID, func() error {
		return s.cfg.Store.Propose(ctx, id, response, scope, true, comment, proposal)
	}))
}

// Proposal is a guest's proposal of a new time, as the store keeps it; OwnProposal the owner's.
type (
	Proposal    = store.Proposal
	OwnProposal = store.OwnProposal
)

// Proposals are the guests' current proposals for the owner's meeting.
func (s *Service) Proposals(ctx context.Context, id model.EventID) ([]store.Proposal, error) {
	got, err := s.cfg.Store.Proposals(ctx, id)
	return got, requestErr(err)
}

// OwnProposal is the time the owner proposed on an invitation; false for none current.
func (s *Service) OwnProposal(ctx context.Context, id model.EventID) (store.OwnProposal, bool, error) {
	p, ok, err := s.cfg.Store.OwnProposal(ctx, id)
	return p, ok, requestErr(err)
}

// proposalOf is the guest's current proposal for the scope; ErrNotFound for none.
func (s *Service) proposalOf(ctx context.Context, id model.EventID, guest string, scope model.EditScope) (store.Proposal, error) {
	all, err := s.cfg.Store.Proposals(ctx, id)
	if err != nil {
		return store.Proposal{}, requestErr(err)
	}
	for _, p := range all {
		if strings.EqualFold(p.Guest, strings.TrimSpace(guest)) && sameOccurrence(p.Scope, scope) {
			return p, nil
		}
	}
	return store.Proposal{}, ErrNotFound
}

func sameOccurrence(a, b model.EditScope) bool {
	if a.Occurrence == nil || b.Occurrence == nil {
		return a.Occurrence == nil && b.Occurrence == nil
	}
	return *a.Occurrence == *b.Occurrence
}

// Proposal is the guest's current proposal for the scope; ErrNotFound for none.
func (s *Service) Proposal(ctx context.Context, id model.EventID, guest string, scope model.EditScope) (store.Proposal, error) {
	return s.proposalOf(ctx, id, guest, scope)
}

// SettleProposal takes the guest's proposal out of the shown ones after the owner accepted it
// (the meeting moved through a meeting change); ErrNotFound for none.
func (s *Service) SettleProposal(ctx context.Context, id model.EventID, guest string, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	p, err := s.proposalOf(ctx, id, guest, scope)
	if err != nil {
		return err
	}
	return requestErr(s.telling(ctx, s.eventAccount(ctx, id), func() error {
		return s.cfg.Store.DeclineProposal(ctx, id, p.Guest, p.Scope, p.EventProposal)
	}))
}

// DeclineProposal turns the guest's proposal down: one that came by mail gets a DECLINECOUNTER
// mailed to the guest (Graph has no such action for its own), and it is no longer shown.
// ErrNotFound for none.
func (s *Service) DeclineProposal(ctx context.Context, id model.EventID, guest string, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	p, err := s.proposalOf(ctx, id, guest, scope)
	if err != nil {
		return err
	}
	e, err := s.Event(ctx, id, nil)
	if err != nil {
		return err
	}
	return requestErr(s.telling(ctx, &e.AccountID, func() error {
		if p.ByMail {
			a, err := s.cfg.Store.Account(ctx, e.AccountID)
			if err != nil {
				return err
			}
			held, err := s.heldCopy(ctx, id)
			if err != nil {
				return err
			}
			message, ok := calendar.DeclineCounterMessage(held, p.Guest, p.Scope.Occurrence, a, s.wording(), s.cfg.Now())
			if !ok {
				return ErrUnreadable
			}
			mail, ok := calendar.MeetingDraft(message, a)
			if !ok {
				return ErrUnreadable
			}
			if err := s.cfg.Store.QueueMeetingMails(ctx, a.ID, []store.MeetingMail{mail}); err != nil {
				return err
			}
		}
		return s.cfg.Store.DeclineProposal(ctx, id, p.Guest, p.Scope, p.EventProposal)
	}))
}

// Forward mails an invitation the owner holds on to people not invited, unchanged, with the
// owner's note (RFC 5546 › 3.2.2.6): they answer its organiser, and the owner's copy stays as it
// is. Over Graph it is Graph's forward, queued for the sync, which tells the organiser. ErrNotEditable for the owner's own meeting (inviting people to it is a meeting change).
func (s *Service) Forward(ctx context.Context, id model.EventID, to []string, note string) error {
	ctx = ownersOwn(ctx)
	e, err := s.Event(ctx, id, nil)
	if err != nil {
		return err
	}
	a, err := s.cfg.Store.Account(ctx, e.AccountID)
	if err != nil {
		return requestErr(err)
	}
	d := e.Occurrence.Details
	if d.Organizer == "" || model.IsOrganizer(d, a.OwnEmails()) {
		return ErrNotEditable
	}
	if a.CalendarVia == model.CalendarViaGraph {
		// Queued as an answer is, for the sync to send through Graph's forward.
		return requestErr(s.telling(ctx, &e.AccountID, func() error {
			return s.cfg.Store.QueueForward(ctx, id, to, note, model.EditScope{})
		}))
	}
	held, err := s.heldCopy(ctx, id)
	if err != nil {
		return err
	}
	message, ok := calendar.ForwardMessage(held, to, note, a, s.wording(), s.cfg.Now())
	if !ok {
		return ErrNotEditable
	}
	mail, ok := calendar.MeetingDraft(message, a)
	if !ok {
		return ErrUnreadable
	}
	return requestErr(s.telling(ctx, &e.AccountID, func() error {
		return s.cfg.Store.QueueMeetingMails(ctx, a.ID, []store.MeetingMail{mail})
	}))
}

// UpdateEventWithNote is UpdateEvent of the owner's meeting with a note for the guests it adds:
// a forward of the owner's own event.
func (s *Service) UpdateEventWithNote(ctx context.Context, id model.EventID, d model.EventDetails, rule *model.RecurrenceRule,
	scope model.EditScope, note string) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.eventAccount(ctx, id), func() error {
		return s.cfg.Store.UpdateEventWithNote(ctx, id, d, rule, scope, note)
	}))
}

// MailsInvitations is whether the engine mails the account's meetings' invitations itself (a
// CalDAV server that does not schedule), so a note can go with one.
func (s *Service) MailsInvitations(ctx context.Context, account model.AccountID) (bool, error) {
	a, err := s.cfg.Store.Account(ctx, account)
	if err != nil {
		return false, requestErr(err)
	}
	if a.CalendarVia == model.CalendarViaGraph {
		return false, nil
	}
	schedules, err := s.cfg.Store.ServerSchedules(ctx, account)
	return !schedules, requestErr(err)
}

// heldCopy is the event's calendar object as the account holds it; ErrUnreadable for none.
func (s *Service) heldCopy(ctx context.Context, id model.EventID) (ical.Component, error) {
	data, err := s.cfg.Store.EventObject(ctx, id)
	if err != nil {
		return ical.Component{}, requestErr(err)
	}
	if data == nil {
		return ical.Component{}, ErrUnreadable
	}
	c, err := ical.Read(data)
	if err != nil {
		return ical.Component{}, ErrUnreadable
	}
	return c, nil
}

// wording is the words of the mails about meetings.
func (s *Service) wording() calendar.MeetingWording {
	if s.cfg.Wording != nil {
		return *s.cfg.Wording
	}
	return calendar.EnglishWording
}
