// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
)

// The invitee's edits of a Graph event: answers, the own reminder and forwards
// (GraphCalendarSyncer+Invitee.swift). Graph answers the organiser itself, so no reply mail is
// written here. Both are the invitee's own and go without If-Match, so an organiser's change since
// does not stop them.

// applyInvitee sends an answer through Graph's action for it, the own reminder, or a forward.
func (s *GraphSyncer) applyInvitee(ctx context.Context, edit model.EventEdit, target *graphTarget, local model.EventSeries, client *graph.Client) error {
	answer, answerable := graphAnswerOf(edit.Response)
	if edit.Kind == model.EditRespond && !answerable {
		// No action for it (no answer, delegated): refused, as Graph would a request it cannot take.
		return graphErr(&graph.Error{Kind: graph.KindStatus, Status: 400})
	}
	id := target.id
	if edit.Scope.Occurrence != nil {
		instance, ok, err := s.instance(ctx, target.id, *edit.Scope.Occurrence, local.Zones, client)
		if err != nil {
			return err
		}
		if !ok {
			return graphErr(graph.ErrNotFound)
		}
		id = instance
	}
	switch edit.Kind {
	case model.EditRespond:
		// Graph refuses a response to a meeting whose organiser asked for none.
		sends := edit.SendReply && target.wantsResponse
		comment := ""
		if sends {
			comment = edit.Comment
		}
		var proposed *graph.TimeSlot
		if p := edit.Proposal; p != nil && sends {
			start, okStart := p.Start.Instant(s.cfg.Zone(), nil)
			end, okEnd := p.End.Instant(s.cfg.Zone(), nil)
			if okStart && okEnd {
				proposed = &graph.TimeSlot{Start: start, End: end}
			}
			if comment == "" {
				comment = p.Note
			}
		}
		if err := client.Respond(ctx, id, answer, sends, comment, proposed); err != nil {
			return graphErr(err)
		}
	case model.EditForward:
		// Exchange sends it and tells the organiser; the event itself does not change.
		return graphErr(client.ForwardEvent(ctx, id, edit.To, edit.Comment))
	case model.EditOwnReminder:
		body := map[string]any{"isReminderOn": edit.Reminder != nil}
		if edit.Reminder != nil {
			body["reminderMinutesBeforeStart"] = *edit.Reminder
		}
		if _, err := client.UpdateEvent(ctx, id, body, ""); err != nil {
			return graphErr(err)
		}
	default:
		return nil
	}
	return s.refreshETag(ctx, target, client)
}

// graphAnswerOf is Graph's action for an answer; false for one Graph has no action for (no
// answer, delegated).
func graphAnswerOf(r model.Response) (graph.Answer, bool) {
	switch r {
	case model.ResponseAccepted:
		return graph.AnswerAccept, true
	case model.ResponseTentative:
		return graph.AnswerTentativelyAccept, true
	case model.ResponseDeclined:
		return graph.AnswerDecline, true
	}
	return "", false
}
