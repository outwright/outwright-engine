// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"maps"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// routing is a daemon with an event's commands that route to a meeting's: create to
// create_meeting when guests are given, update and delete to theirs when the event has guests
// (has_guests). update_meeting declines when declined is set.
func routing(declined bool) *fakeConn {
	str := func(name string) protocol.Param { return protocol.Param{Name: name, Kind: protocol.KindString} }
	id := protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1}
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{
		{Name: "calendar.create", CLIPath: "event new", Class: protocol.ClassChange, Available: true,
			Params:    []protocol.Param{{Name: "title", Kind: protocol.KindString, Required: true, Positional: 1}, str("guests")},
			CLIRoutes: []protocol.CLIRoute{{Given: "guests", Command: "calendar.create_meeting"}}},
		{Name: "calendar.create_meeting", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{{Name: "title", Kind: protocol.KindString, Required: true}, str("guests"), {Name: "from", Kind: protocol.KindString, CLIName: "as"}}},
		{Name: "calendar.update", CLIPath: "event edit", Class: protocol.ClassChange, Available: true,
			Params:    []protocol.Param{id, str("title")},
			CLIRoutes: []protocol.CLIRoute{{OnCode: "has_guests", Command: "calendar.update_meeting"}}},
		{Name: "calendar.update_meeting", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{id, str("title"), {Name: "invite", Kind: protocol.KindString, CLIName: "add-guest"}}},
	}})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		switch {
		case req.Command == "calendar.update":
			return protocol.Event{Type: protocol.TypeError, Code: "has_guests", Msg: "it has guests"}
		case req.Command == "calendar.update_meeting" && declined:
			return protocol.Event{Type: protocol.TypeError, Code: protocol.CodeDeclined, Msg: "you said no"}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done."}
	}
	return f
}

// An event's command goes to a meeting's where it should: given guests, given an option only the
// meeting's takes, or when the event turns out to have guests; each time with the params the
// meeting's command takes.
func TestAnEventsCommandGoesToTheMeetings(t *testing.T) {
	for _, c := range []struct {
		args []string
		sent []protocol.CommandRequest
	}{
		{[]string{"event", "new", "Lunch"}, []protocol.CommandRequest{{Command: "calendar.create", Params: map[string]string{"title": "Lunch"}}}},
		{[]string{"event", "new", "Lunch", "--guests", "bo@example.org"},
			[]protocol.CommandRequest{{Command: "calendar.create_meeting", Params: map[string]string{"title": "Lunch", "guests": "bo@example.org"}}}},
		{[]string{"event", "new", "Lunch", "--guests", "bo@example.org", "--as", "me@example.org"},
			[]protocol.CommandRequest{{Command: "calendar.create_meeting", Params: map[string]string{"title": "Lunch", "guests": "bo@example.org", "from": "me@example.org"}}}},
		{[]string{"event", "edit", "e1", "--title", "Later"}, []protocol.CommandRequest{
			{Command: "calendar.update", Params: map[string]string{"id": "e1", "title": "Later"}},
			{Command: "calendar.update_meeting", Params: map[string]string{"id": "e1", "title": "Later"}}}},
		{[]string{"event", "edit", "e1", "--add-guest", "cy@example.org"},
			[]protocol.CommandRequest{{Command: "calendar.update_meeting", Params: map[string]string{"id": "e1", "invite": "cy@example.org"}}}},
	} {
		f := routing(false)
		if code, _, errOut := runCLI(t, f, c.args...); code != exitDone {
			t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			continue
		}
		if len(f.sent) != len(c.sent) {
			t.Errorf("%v: sent %v", c.args, f.sent)
			continue
		}
		for i, want := range c.sent {
			if got := f.sent[i]; got.Command != want.Command || !maps.Equal(got.Params, want.Params) {
				t.Errorf("%v: sent %s %v, want %s %v", c.args, got.Command, got.Params, want.Command, want.Params)
			}
		}
	}
}

// A meeting's command you decline after the event's was turned back is declined, and nothing
// further runs.
func TestADeclinedRouteIsDeclined(t *testing.T) {
	f := routing(true)
	if code, _, _ := runCLI(t, f, "event", "edit", "e1", "--title", "Later"); code != exitDeclined || len(f.sent) != 2 {
		t.Errorf("exit %d, sent %v", code, f.sent)
	}
}
