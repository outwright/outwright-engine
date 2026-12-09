// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// findAs runs calendar.find on the owner's own connection (owned) or another.
func (f *fixture) findAs(owned bool, params map[string]string) (calendarcmd.FoundAnswer, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("calendar.find", params)
	if err != nil {
		return calendarcmd.FoundAnswer{}, err
	}
	res, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: owned}, nobody{})
	if err != nil {
		return calendarcmd.FoundAnswer{}, err
	}
	return payload[calendarcmd.FoundAnswer](f.t, res), nil
}

// The phone's handover finds an account's calendar by the address its server gave it, whole or
// as its path, and a subscribed one by its key in either form a UUID is written; what is no
// calendar here is not_found.
func TestACalendarIsFoundByItsServerAddress(t *testing.T) {
	f := newFixture(t)
	feed := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
		return httpserver.Response{Status: 200, Body: []byte(event("pub", "Published", 4))}
	})
	f.connect()
	list, _ := answer[calendarcmd.CalendarsAnswer](f, "calendar.list", nil, "")
	if len(list.Calendars) != 1 {
		t.Fatalf("calendars %+v", list.Calendars)
	}
	work := list.Calendars[0].ID
	for _, href := range []string{f.work.String(), f.work.Path, strings.TrimSuffix(f.work.Path, "/")} {
		found, err := f.findAs(true, map[string]string{"account": string(f.account.ID), "href": href})
		if err != nil || found.Calendar != work {
			t.Errorf("%q: %+v %v", href, found, err)
		}
	}
	if _, err := f.findAs(true, map[string]string{"account": string(f.account.ID), "href": "/cal/elsewhere/"}); code(err) != protocol.CodeNotFound {
		t.Errorf("an unknown calendar: %v", err)
	}
	if _, err := f.run("subscriptions.add", map[string]string{"address": feed.URL + "/feed.ics"}); err != nil {
		t.Fatal(err)
	}
	subs, err := f.env.DAV.Subscribed(ctx)
	if err != nil || len(subs) != 1 {
		t.Fatalf("subscribed %+v %v", subs, err)
	}
	key := subs[0].Key
	if len(key) == 32 {
		key = key[:8] + "-" + key[8:12] + "-" + key[12:16] + "-" + key[16:20] + "-" + key[20:]
	}
	found, err := f.findAs(true, map[string]string{"href": "subscription:" + strings.ToUpper(key)})
	if err != nil || found.Calendar != subs[0].Calendar.ID.Wire() {
		t.Errorf("the subscription: %+v %v", found, err)
	}
}

// calendar.find is the app's own: refused on any other connection.
func TestFindingACalendarIsTheOwnersAlone(t *testing.T) {
	f := newFixture(t)
	f.connect()
	if _, err := f.findAs(false, map[string]string{"account": string(f.account.ID), "href": f.work.String()}); code(err) != protocol.CodeRefused {
		t.Errorf("got %v", err)
	}
	spec, _, err := f.registry.Resolve("calendar.find", map[string]string{"href": "x"})
	if err != nil || !spec.Command.NotForAgents {
		t.Errorf("not for agents: %v %v", spec.Command.NotForAgents, err)
	}
}
