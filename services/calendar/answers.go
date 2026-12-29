// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"net/url"
	"slices"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// done records the server's taking the change. The owner's answers among its edits are each
// recorded at their own revision, with the COUNTER of one that proposes a new time (it goes by
// mail whoever sends the REPLY), and where the copy leaves its replies to the client (RouteApp:
// SCHEDULE-AGENT=CLIENT, or a server that does not schedule) and the owner asked for one, with its
// REPLY queued in the same store step, so it is sent once. One that was to go without a response
// onto an object the server schedules is recorded as sent by the server. What is left (the
// owner's own meeting made, changed or deleted) goes with the mails it owes its guests. replies
// false: the answers' REPLYs are not the engine's to send (a scheduled copy took them over).
func (s *Syncer) done(ctx context.Context, change queued, w written, calendar ical.Component, series model.EventSeries, replies bool) error {
	// The revision of the edit before the first one sent.
	before := change.Revision - len(change.Edits)
	schedules, err := s.store.ServerSchedules(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	route := Route(calendar, schedules)
	recordedUpTo, recorded := 0, false
	for i, edit := range change.Edits {
		if edit.Kind != model.EditRespond {
			continue
		}
		revision := before + i + 1
		var reply *store.MeetingMail
		if replies && edit.SendReply && route == RouteApp {
			reply = s.replyDraft(calendar, edit)
		}
		if err := s.store.RespondDone(ctx, change.Event, store.RespondDone{
			EventDone: store.EventDone{Revision: revision, Href: w.href, ETag: w.etag, ICS: w.ics, Series: series,
				ScheduleTag: w.scheduleTag, BuiltOn: change.object},
			Reply: reply, Counter: s.counterDraft(calendar, edit), RepliedByServer: !edit.SendReply && route == RouteServer,
		}); err != nil {
			return storeErr(err)
		}
		recordedUpTo, recorded = revision, true
	}
	if recorded && recordedUpTo == change.Revision {
		return nil
	}
	mails, err := s.meetingMails(ctx, change, &calendar)
	if err != nil {
		return err
	}
	return storeErr(s.store.MeetingChangeDone(ctx, change.Event, store.EventDone{Revision: change.Revision, Href: w.href,
		ETag: w.etag, ICS: w.ics, Series: series, ScheduleTag: w.scheduleTag, BuiltOn: change.object}, mails))
}

// replyDraft is the REPLY mail for one answer, as a draft; nil when the object has nothing to
// reply to.
func (s *Syncer) replyDraft(calendar ical.Component, edit model.EventEdit) *store.MeetingMail {
	message, ok := ReplyMessage(calendar, edit.Response, edit.Scope.Occurrence, s.account, s.wording, s.now(), edit.Comment)
	if !ok {
		return nil
	}
	d, ok := draft(message, s.account)
	if !ok {
		return nil
	}
	return &d
}

// scheduleTagSince is, for an answer that is to go without a response, the object's Schedule-Tag
// as the server holds it now (the choice was offered on the last one held, and the server may
// have scheduled the copy since). Empty when there is none, or nothing to ask.
func (s *Syncer) scheduleTagSince(ctx context.Context, change queued, href *url.URL, client *dav.CalDAV) (string, error) {
	if !withholdsAny(change.Edits) {
		return "", nil
	}
	held, err := s.store.ScheduleTag(ctx, change.Event)
	if err != nil {
		return "", storeErr(err)
	}
	if held != "" {
		return "", nil
	}
	server, err := s.fetch(ctx, href, client)
	if err != nil || server.found == nil {
		return "", err
	}
	return server.found.ScheduleTag, nil
}

// landedETag is the ETag a write landed with: the answer's, else the object's as the server
// holds it now; empty when neither is known.
func (s *Syncer) landedETag(ctx context.Context, answer dav.PutAnswer, href *url.URL, client *dav.CalDAV) string {
	if answer.ETag != "" {
		return answer.ETag
	}
	server, err := s.fetch(ctx, href, client)
	if err != nil || server.found == nil {
		return ""
	}
	return server.found.ETag
}

func isAnswer(e model.EventEdit) bool { return e.Kind == model.EditRespond }

// withholdsAny is an answer among edits that is to go without a response.
func withholdsAny(edits []model.EventEdit) bool {
	return slices.ContainsFunc(edits, func(e model.EventEdit) bool { return e.Kind == model.EditRespond && !e.SendReply })
}

// createStart is what a create starts from, and whether an answer to be sent follows it as a
// second write. An answer to be sent never rides in the create: RFC 6638 leaves a REPLY for a new
// object unsaid (› 3.2.2.2), so the invitation goes as it came and the answer as a change to it
// (› 3.2.2.3). When any answer queued with it is to go without a response, the copy is made the
// client's to answer from (› 7.1): the server then sends none of them, and the engine mails those
// to be sent. With a server that does not schedule, the answers ride in the create and the engine
// mails them.
func createStart(later []model.EventEdit, calendar ical.Component, serverSchedules bool) (ical.Component, bool) {
	start := calendar
	if withholdsAny(later) {
		start = ical.SettingScheduleAgentClient(calendar)
	}
	return start, Route(start, serverSchedules) == RouteServer && slices.ContainsFunc(later, isAnswer)
}
