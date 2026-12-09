// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	calsvc "github.com/outwright/outwright-engine/services/calendar"
)

// The app's own calendar commands beside the editor: the owner's reminder on an invitation,
// giving up a change the server refused, the default calendar, the changes not yet sent, and a
// subscription's preview, name and colour.

// CountAnswer is calendar.pending's answer.
type CountAnswer struct {
	Count int `json:"count"`
}

// DefaultAnswer is calendar.default's answer: the calendar new events now go in.
type DefaultAnswer struct {
	Calendar string `json:"calendar"`
}

// PreviewAnswer is subscriptions.preview's answer: the feed's name (its text) and how many events
// it holds.
type PreviewAnswer struct {
	Name   string `json:"name"`
	Events int    `json:"events"`
}

func settingsRead(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.pending", Title: "Count unsent calendar changes", Group: eventsGroup,
				Summary: "Count the account's calendar changes not on the server yet.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{{Name: "account", Kind: protocol.KindID, Required: true, Of: protocol.OfAccount, Help: "The account: you@example.org"}},
				Trusted: []string{"count"},
			},
			Run: d.pendingCount,
		},
		{
			Command: protocol.Command{
				Name: "subscriptions.preview", Title: "Preview a published calendar", Group: calendarsGroup,
				Summary: "Look at a calendar published on the web without subscribing: its name and how many events it has.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true,
				Params: []protocol.Param{{Name: "address", Kind: protocol.KindString, Required: true, Secret: true,
					Help: "Link of the calendar (paste it; it is not shown)"}},
				Trusted: []string{"events"},
			},
			Run: d.preview,
		},
		findSpec(d),
	}
}

func settingsChange(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.reminder", CLIPath: "event reminder", Title: "Set your reminder on an invitation", Group: eventsGroup,
				Summary: "Set your own reminder on an invitation, or one occurrence of it. Leave out the time to take it off.",
				Class:   protocol.ClassChange,
				Params: append(eventParams(), protocol.Param{Name: "minutes", Kind: protocol.KindInt, Unit: protocol.UnitMinutes, CLIName: "before",
					Help: "How long before the start you are reminded: 15m, 1h, 1d; no reminder when left out"}),
				Trusted: []string{"id"},
			},
			Run:      d.reminder,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.discard_failed", Title: "Give up a refused change", Group: eventsGroup,
				Summary: "Give up a change of yours the server refused. The server's version comes back.",
				Class:   protocol.ClassDelete, Destructive: true,
				Params:  []protocol.Param{idParam},
				Trusted: []string{"id"},
			},
			Run:      d.discardFailed,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.default", CLIPath: "calendars default", Title: "Choose the default calendar", Group: calendarsGroup,
				Summary: "Choose the calendar new events go in.",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{{Name: "calendar", Kind: protocol.KindID, Required: true, Of: protocol.OfCalendar, Positional: 1,
					Help: "The calendar, by name: Work"}},
				Trusted: []string{"calendar"},
			},
			Run:      d.setDefault,
			Accounts: d.calendarAccount,
		},
		{
			Command: protocol.Command{
				Name: "subscriptions.update", CLIPath: "calendars edit", Title: "Rename a subscribed calendar", Group: calendarsGroup,
				Summary: "Rename and recolour a calendar you subscribe to.",
				Class:   protocol.ClassChange,
				Params: []protocol.Param{{Name: "calendar", Kind: protocol.KindID, Required: true, Of: protocol.OfCalendar, Positional: 1,
					Help: "The subscribed calendar, by name: Holidays"},
					{Name: "name", Kind: protocol.KindString, Help: "Its new name: Holidays; its name stays when left out"},
					{Name: "color", Kind: protocol.KindString, Help: "Its colour: #3366cc; its colour stays when left out"}},
				Trusted: calendarTrusted,
			},
			Run: d.updateSubscription,
		},
	}
}

func (d Deps) reminder(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	e, scope, err := d.target(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if !e.IsInvitation {
		return commands.Result{}, &commands.Failure{Code: CodeNotEditable, Msg: "This is your own event: its reminder is changed with the event.",
			Use: "calendar.update"}
	}
	var minutes *int
	if text, given := req.Params["minutes"]; given {
		m, _ := strconv.Atoi(text)
		if m < 0 || m > maxReminder {
			return commands.Result{}, reminderFailure("minutes")
		}
		minutes = &m
	}
	if err := d.DAV.SetOwnReminder(ctx, e.ID, minutes, scope); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	said := "Your reminder is off."
	if minutes != nil {
		said = reminded(*minutes)
	}
	return commands.Result{Payload: IDAnswer{ID: e.ID.Wire()}, Answer: said}, nil
}

func (d Deps) discardFailed(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	e, err := d.DAV.Event(ctx, id, nil)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if err := d.DAV.DiscardFailedChange(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: "Your change is given up; the server's version is back."}, nil
}

func (d Deps) setDefault(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := calendarID(req.Params["calendar"])
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.SetDefaultCalendar(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: DefaultAnswer{Calendar: id.Wire()}, Answer: "New events now go in that calendar."}, nil
}

func (d Deps) pendingCount(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	account := model.AccountID(req.Params["account"])
	if _, err := d.DAV.AccountAddress(ctx, account); err != nil {
		return commands.Result{}, failure(err)
	}
	n, err := d.DAV.UnsentChanges(ctx, account, true)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: CountAnswer{Count: n}, Answer: count(n, "change") + " not on the server yet."}, nil
}

func (d Deps) preview(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	p, err := d.DAV.PreviewSubscription(ctx, req.Params["address"])
	var failed *calsvc.SubscriptionError
	if errors.As(err, &failed) {
		payload, _ := json.Marshal(map[string]string{"failure": string(failed.Failure)})
		return commands.Result{}, &commands.Failure{Code: CodeSubscriptionFailed, Msg: "The calendar could not be fetched: " +
			subscriptionFailure(string(failed.Failure)), Payload: payload}
	}
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: PreviewAnswer{Name: p.Name, Events: p.Events}, Answer: count(p.Events, "event")}, nil
}

func (d Deps) updateSubscription(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := calendarID(req.Params["calendar"])
	if err != nil {
		return commands.Result{}, err
	}
	// What is not given stays as it is.
	current, err := d.DAV.Calendar(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	name := current.Name
	if text, given := req.Params["name"]; given {
		if name = strings.TrimSpace(text); name == "" || len(name) > maxTitle {
			return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Give it a name, not too long.", Param: "name"}
		}
	}
	color := current.Color
	if text, given := req.Params["color"]; given {
		if color, err = colorOf(text); err != nil {
			return commands.Result{}, err
		}
	}
	sub, err := d.DAV.UpdateSubscription(ctx, id, name, color)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	refused, err := d.DAV.RefusedEventCount(ctx, id)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: SubscriptionAnswer{Calendar: calendarRow(sub.Calendar, &sub, refused)}, Answer: "Changed the calendar's name and colour."}, nil
}

// reminded says when a reminder comes: "You are reminded 15 minutes before it starts."
func reminded(minutes int) string {
	if minutes == 0 {
		return "You are reminded when it starts."
	}
	n, unit := minutes, "minute"
	switch {
	case minutes%(24*60) == 0:
		n, unit = minutes/(24*60), "day"
	case minutes%60 == 0:
		n, unit = minutes/60, "hour"
	}
	if n != 1 {
		unit += "s"
	}
	return "You are reminded " + strconv.Itoa(n) + " " + unit + " before it starts."
}
