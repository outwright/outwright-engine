// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"net/url"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// maxHref is the longest server address calendar.find takes.
const maxHref = 4096

// FoundAnswer is calendar.find's answer: the calendar's id.
type FoundAnswer struct {
	Calendar string `json:"calendar"`
}

// findSpec is calendar.find: the phone's handover names the calendars the owner chose to show and
// coloured by the address their server gave them, which only this finds. The app's own.
func findSpec(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "calendar.find", Title: "Find a calendar by its server address", Group: calendarsGroup,
			Summary: "The id of the account's calendar at the address its server gave it, or of the subscribed calendar subscription:<key>.",
			Class:   protocol.ClassRead, Read: true, NotForAgents: true,
			Params: []protocol.Param{
				{Name: "account", Kind: protocol.KindID},
				{Name: "href", Kind: protocol.KindString, Required: true},
			},
			Trusted: []string{"calendar"},
		},
		Run: func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
			if !req.Owner {
				return commands.Result{}, commands.Fail(protocol.CodeRefused, "Only the Outwright app does this.")
			}
			return d.find(ctx, req, sink)
		},
	}
}

func (d Deps) find(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	href := req.Params["href"]
	if len(href) > maxHref {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the address is too long")
	}
	if key, ok := strings.CutPrefix(href, subscriptionPrefix); ok {
		subs, err := d.DAV.Subscribed(ctx)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		for _, s := range subs {
			if subscriptionKey(s.Key) == subscriptionKey(key) {
				return found(s.Calendar.ID), nil
			}
		}
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "no such calendar")
	}
	all, err := d.DAV.Calendars(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	account := model.AccountID(strings.ToLower(req.Params["account"]))
	wanted := hrefPath(href)
	for _, c := range all {
		if c.AccountID == "" || !strings.EqualFold(string(c.AccountID), string(account)) {
			continue
		}
		if c.Href == href || (wanted != "" && hrefPath(c.Href) == wanted) {
			return found(c.ID), nil
		}
	}
	return commands.Result{}, commands.Fail(protocol.CodeNotFound, "no such calendar")
}

func found(id model.CalendarID) commands.Result {
	return commands.Result{Payload: FoundAnswer{Calendar: id.Wire()}, Answer: "Found the calendar."}
}

// subscriptionPrefix begins a subscribed calendar's href, before its key.
const subscriptionPrefix = "subscription:"

// subscriptionKey is a key as compared: a UUID in any case, with its dashes or without.
func subscriptionKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(key, "-", ""))
}

// hrefPath is the path an address names, unescaped and without its last slash: the same calendar
// whether its server's address is written whole or as its path; "" when it reads as neither.
func hrefPath(href string) string {
	u, err := url.Parse(href)
	if err != nil || u.Path == "" {
		return ""
	}
	return strings.TrimSuffix(u.Path, "/")
}
