// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// The owner's changes the server's newer version met (a 412), held beside it as the app's
// conflict banner shows them: calendar.conflicts lists them, calendar.resolve keeps the owner's
// (Apply again) or the server's (Discard), and calendar.resolve_meeting applies again a change
// that tells people (a meeting's guests, an invitation's organiser), which is a send.

// conflictTrusted are the fields of a conflict that are ours.
var conflictTrusted = append([]string{"changes", "tells"}, eventTrusted...)

// conflictRead is calendar.conflicts.
func conflictRead(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "calendar.conflicts", CLIPath: "event conflicts", Title: "List event conflicts", Group: eventsGroup,
			Summary: "Show your changes that clashed with a newer version on the server. Both versions are shown.",
			Class:   protocol.ClassRead, Read: true,
			Trusted: conflictTrusted,
		},
		Run: d.conflicts,
	}
}

// conflictChange is calendar.resolve (change) and calendar.resolve_meeting (send).
func conflictChange(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.resolve", CLIPath: "event resolve", Title: "Resolve an event conflict", Group: eventsGroup,
				Summary: "Settle a clash: keep your version (sent again) or the server's (yours dropped).",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{idParam,
					{Name: "keep", Kind: protocol.KindString, Required: true, Choices: []string{"mine", "theirs"},
						CLIChoices: map[string]string{"server": "theirs"}, Help: "Which version to keep: mine or server"}},
				Trusted: eventTrusted,
				// Sending a meeting's change again tells the people it concerns.
				CLIRoutes: []protocol.CLIRoute{{OnCode: CodeHasGuests, Command: "calendar.resolve_meeting"}},
			},
			Prepare:  commands.TheirsIsDelete,
			Run:      d.resolve,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.resolve_meeting", Title: "Apply a meeting's change again", Group: eventsGroup,
				Summary: "Settle a meeting's clash by sending your version again, over the server's. The people it concerns are told.",
				Class:   protocol.ClassSend,
				Params:  []protocol.Param{idParam},
				Trusted: eventTrusted,
			},
			Prepare:  d.prepareResolve,
			Run:      d.resolveMeeting,
			Confirm:  d.confirmResolve,
			Accounts: d.eventAccount,
		},
	}
}

// heldConflict is an event's conflict as a command sees it: the event as the server holds it, at
// the occurrence the owner's last change was of, the owner's changes in order, and how many
// people applying them again tells.
type heldConflict struct {
	event model.CalendarEvent
	held  []model.EventEdit
	tells int
}

// mine is the owner's version: the last held change.
func (c heldConflict) mine() model.EventEdit { return c.held[len(c.held)-1] }

// title is the meeting's title as the owner's version gives it, else the server's.
func (c heldConflict) title() string {
	if m := c.mine(); m.Details != nil {
		return m.Details.Title
	}
	return c.event.Occurrence.Details.Title
}

// held reads the event's conflict; no_conflict when it holds none.
func (d Deps) held(ctx context.Context, id model.EventID) (heldConflict, error) {
	held, err := d.DAV.HeldEventChanges(ctx, id)
	if err != nil {
		return heldConflict{}, failure(err)
	}
	c := heldConflict{held: held}
	c.event, err = d.DAV.Event(ctx, id, c.mine().Scope.Occurrence)
	if errors.Is(err, davsync.ErrNotFound) && c.mine().Scope.Occurrence != nil {
		c.event, err = d.DAV.Event(ctx, id, nil)
	}
	if err != nil {
		return heldConflict{}, failure(err)
	}
	if c.tells, err = d.tells(ctx, c.event, held); err != nil {
		return heldConflict{}, err
	}
	return c, nil
}

// tells is how many people applying the held changes again tells, as the queue would: the guests
// of a meeting the account organises (each once, those of the server's version and of the owner's)
// for a change of the event itself, and the organiser for an answer that goes with a reply.
func (d Deps) tells(ctx context.Context, e model.CalendarEvent, held []model.EventEdit) (int, error) {
	own, err := d.DAV.AccountAddresses(ctx, e.AccountID)
	if err != nil {
		return 0, failure(err)
	}
	organises := func(details model.EventDetails) bool {
		return details.Organizer != "" && model.IsOrganizer(details, own)
	}
	guests, ownMeeting, replies := map[string]bool{}, organises(e.Occurrence.Details), false
	for _, edit := range held {
		switch edit.Kind {
		case model.EditCreate, model.EditUpdate, model.EditDelete:
			if edit.Details != nil && organises(*edit.Details) {
				ownMeeting = true
				guestsOf(*edit.Details, guests)
			}
		case model.EditRespond:
			replies = replies || edit.SendReply
		}
	}
	n := 0
	if ownMeeting && heldChangesDetails(held) {
		if err := d.guestSet(ctx, e, model.EditScope{}, guests); err != nil {
			return 0, err
		}
		for _, o := range own {
			delete(guests, o)
		}
		n = len(guests)
	}
	if replies {
		n++
	}
	return n, nil
}

// heldChangesDetails is whether a held change is of the event itself (made, changed or deleted),
// which its guests are told of.
func heldChangesDetails(held []model.EventEdit) bool {
	for _, e := range held {
		switch e.Kind {
		case model.EditCreate, model.EditUpdate, model.EditDelete:
			return true
		}
	}
	return false
}

func (d Deps) conflicts(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	ids, err := d.DAV.EventConflicts(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	zone, tokens := d.DAV.Zone(), d.tokens()
	answer := ConflictsAnswer{Conflicts: make([]Conflict, 0, len(ids))}
	for _, id := range ids {
		c, err := d.held(ctx, id)
		if err != nil {
			continue
		}
		e := c.event
		server := row(e, zone, true, tokens.of(ctx, e))
		out := Conflict{ID: id.Wire(), Calendar: e.CalendarID.Wire(), Account: string(e.AccountID), Changes: len(c.held),
			Tells: c.tells, Server: &server}
		if mine := c.mine(); mine.Details != nil {
			v := version(e, *mine.Details, zone)
			out.Mine = &v
			out.Mine.Occurrence = server.Occurrence
		}
		answer.Conflicts = append(answer.Conflicts, out)
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Conflicts), "conflict")}, nil
}

// version is the event with the owner's held details, as calendar.event shows an event.
func version(e model.CalendarEvent, details model.EventDetails, zone *time.Location) Event {
	e.Occurrence.Details = details
	e.Occurrence.AllDayStart, e.Occurrence.AllDayEnd = 0, 0
	if details.Start.IsDate() {
		key := func(t model.EventTime) int { return t.Wall.Year*10_000 + t.Wall.Month*100 + t.Wall.Day }
		e.Occurrence.AllDayStart, e.Occurrence.AllDayEnd = key(details.Start), key(details.End)
	} else {
		e.Occurrence.Start, _ = details.Start.Instant(zone, nil)
		e.Occurrence.End, _ = details.End.Instant(zone, nil)
	}
	return row(e, zone, true, "")
}

func (d Deps) resolve(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	c, err := d.held(ctx, id)
	if err != nil {
		return commands.Result{}, err
	}
	if req.Params["keep"] == "theirs" {
		if err := d.DAV.DiscardEventConflict(ctx, id); err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(c.event.AccountID)
		return d.answerEvent(ctx, id, nil, saying("Kept the server's version; yours is dropped."))
	}
	if c.tells > 0 {
		return commands.Result{}, &commands.Failure{Code: CodeHasGuests, Msg: "Sending your version again tells the people the meeting concerns.",
			Use: "calendar.resolve_meeting"}
	}
	if err := d.DAV.ApplyEventConflictAgain(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.event.AccountID)
	return d.answerEvent(ctx, id, nil, saying("Kept your version; it is sent again."))
}

func (d Deps) prepareResolve(ctx context.Context, req commands.Request) (any, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return nil, err
	}
	c, err := d.held(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.tells == 0 {
		return nil, &commands.Failure{Code: CodeNoGuests, Msg: "Sending your version again tells no one: it is an event, not a meeting.",
			Use: "calendar.resolve"}
	}
	return c, nil
}

// preparedResolve is the conflict the gate read for this request, else read now.
func (d Deps) preparedResolve(ctx context.Context, req commands.Request) (heldConflict, error) {
	if c, ok := req.Prepared.(heldConflict); ok {
		return c, nil
	}
	c, err := d.prepareResolve(ctx, req)
	if err != nil {
		return heldConflict{}, err
	}
	return c.(heldConflict), nil
}

// resolveMeeting applies the owner's held change again, which the account's sync tells the people
// it concerns. Under the drafts rule nothing is done, as for the meeting commands.
func (d Deps) resolveMeeting(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if req.DraftsOnly {
		return commands.Result{}, commands.Fail(protocol.CodeRefused,
			"You let agents only write drafts, and sending your version again tells people, so nothing is changed.")
	}
	c, err := d.preparedResolve(ctx, req)
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.ApplyEventConflictAgain(ctx, c.event.ID); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(c.event.AccountID)
	return d.answerEvent(ctx, c.event.ID, nil, saying("Kept your version; it is sent again, and the people it concerns are told."))
}

// confirmResolve is the question applying a meeting's change again asks the owner: the meeting by
// the owner's title and how many people are told.
func (d Deps) confirmResolve(req commands.Request) protocol.Ask {
	c, ok := req.Prepared.(heldConflict)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
		defer cancel()
		var err error
		if c, err = d.preparedResolve(ctx, req); err != nil {
			return protocol.Ask{Text: "Apply your change of a meeting again?"}
		}
	}
	people := "1 person is"
	if c.tells != 1 {
		people = strconv.Itoa(c.tells) + " people are"
	}
	if heldChangesDetails(c.held) {
		people = guestsAre(c.tells)
	}
	text := "Apply your change of " + strconv.Quote(c.title()) + " again, over the server's version? " + people + " sent it."
	report, _ := json.Marshal(map[string]any{"title": c.title(), "told": c.tells})
	return protocol.Ask{Text: text, Report: report}
}
