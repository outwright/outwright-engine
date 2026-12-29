// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package names

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// fakeLists answers each list command from a fixed payload and counts what it was asked.
type fakeLists struct {
	payload map[string]string
	asked   map[string]int
}

func (l *fakeLists) Run(_ context.Context, req protocol.CommandRequest, _ func(protocol.Event)) (protocol.Event, error) {
	l.asked[req.Command]++
	return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(l.payload[req.Command])}, nil
}

func newLists() *fakeLists {
	return &fakeLists{asked: map[string]int{}, payload: map[string]string{
		"accounts.list": `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Home","address":"me@example.net"}]}`,
		"mail.folders":  `{"folders":[{"id":"f1","account":"a1","name":"Receipts"},{"id":"f2","account":"a2","name":"Receipts"}]}`,
		"calendar.list": `{"calendars":[{"id":"c1","account":"a1","name":"Family"}]}`,
	}}
}

var command = protocol.Command{Params: []protocol.Param{
	{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount},
	{Name: "folder", Kind: protocol.KindID, Of: protocol.OfFolder},
	{Name: "calendars", Kind: protocol.KindIDs, Of: protocol.OfCalendar},
}}

// thingLists answers the accounts, a contacts search, an events search and a day's events.
func thingLists() *fakeLists {
	l := newLists()
	l.payload["contacts.search"] = `{"contacts":[
	 {"id":"c1","account":"a1","book":"b1","name":"Anna Berg","emails":[{"value":"anna@example.org"}]},
	 {"id":"c2","account":"a1","book":"b1","name":"Dan Berg","emails":[{"value":"dan@example.org"}]},
	 {"id":"c3","account":"a2","book":"b2","name":"Dan Berg","emails":[{"value":"dan@example.org"}]},
	 {"id":"c4","account":"a1","book":"b1","name":"Annabel Ek"},
	 {"id":"c5","account":"a1","book":"b1","name":"Bo Ek"},{"id":"c6","account":"a1","book":"b3","name":"Bo Ek"}]}`
	l.payload["contacts.books"] = `{"books":[{"id":"b1","account":"a1","name":"Friends"},{"id":"b2","account":"a2","name":"Work"},{"id":"b3","account":"a1","name":"Club"}]}`
	l.payload["calendar.search"] = `{"events":[
	 {"id":"e1","calendar":"k1","start":"2026-12-01T16:00:00Z","title":"Beer"},
	 {"id":"e2","calendar":"k1","start":"2026-12-14T17:30:00Z","title":"OF","series":true,"occurrence":"20261214T173000Z"},
	 {"id":"e3","calendar":"k1","start":"2026-12-21T17:30:00Z","title":"OF"}]}`
	l.payload["calendar.events"] = `{"events":[
	 {"id":"e2","calendar":"k1","start":"2026-12-14T17:30:00Z","title":"OF","series":true,"occurrence":"20261214T173000Z"}]}`
	return l
}

var contactCommand = protocol.Command{Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Of: protocol.OfContact}}}

var eventCommand = protocol.Command{Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Of: protocol.OfEvent},
	{Name: "occurrence", Kind: protocol.KindString}}}

// failingSearch fails every search with the daemon's reason.
type failingSearch struct{}

func (failingSearch) Run(context.Context, protocol.CommandRequest, func(protocol.Event)) (protocol.Event, error) {
	return protocol.Event{Type: protocol.TypeError, Code: "contacts.search_failed", Msg: "the store is busy"}, nil
}

// A person's words become the values the daemon takes: numbers, initials, names, titles and days
// are looked up in the daemon's lists, which are read once, and an agent's ids are left alone.
func TestAPersonsWordsBecomeValues(t *testing.T) {
	ctx := context.Background()
	resolve := func(r *Resolver, cmd protocol.Command, params map[string]string) error {
		return r.Resolve(ctx, cmd, params)
	}

	if !t.Run("an account is its number, its initials, its name or its address, a number is a place before a name, and an agent's number is none", func(t *testing.T) {
		l := newLists()
		l.payload["accounts.list"] = `{"accounts":[{"id":"a1","name":"2","address":"me@example.org"},{"id":"a2","name":"Home","initials":"HM","address":"me@example.net"}]}`
		for value, want := range map[string]string{"1": "a1", "2": "a2", "hm": "a2", "me@example.net": "a2"} {
			params := map[string]string{"account": value}
			if err := resolve(&Resolver{Run: l, Numbers: true}, command, params); err != nil || params["account"] != want {
				t.Errorf("%q: params %v, %v", value, params, err)
			}
		}
		for _, value := range []string{"0", "3", "-1"} {
			if err := resolve(&Resolver{Run: l, Numbers: true}, command, map[string]string{"account": value}); err == nil {
				t.Errorf("%q named an account", value)
			}
		}
		if err := resolve(&Resolver{Run: l}, command, map[string]string{"account": "1"}); err == nil {
			t.Error("a number named an account without numbers on")
		}
	}) {
		return
	}
	if !t.Run("an empty value is left for the daemon with no list read, a list given is not read again, and a folder is looked for in its account", func(t *testing.T) {
		l := newLists()
		params := map[string]string{"account": "", "folder": "", "calendars": ""}
		if err := resolve(&Resolver{Run: l}, command, params); err != nil || len(l.asked) != 0 || params["account"] != "" || params["folder"] != "" || params["calendars"] != "" {
			t.Errorf("params %v, %v, asked %v", params, err, l.asked)
		}
		r := &Resolver{Run: l}
		r.Know(protocol.OfAccount, json.RawMessage(l.payload["accounts.list"]))
		params = map[string]string{"account": "Home"}
		if err := resolve(r, command, params); err != nil || params["account"] != "a2" || l.asked["accounts.list"] != 0 {
			t.Errorf("params %v, %v, asked %v", params, err, l.asked)
		}
		params = map[string]string{"account": "me@example.net", "folder": "receipts"}
		if err := resolve(&Resolver{Run: newLists()}, command, params); err != nil || params["account"] != "a2" || params["folder"] != "f2" {
			t.Fatalf("params %v, %v", params, err)
		}
		var e *Error
		if err := resolve(&Resolver{Run: newLists()}, command, map[string]string{"folder": "Receipts"}); !errors.As(err, &e) || e.Param != "folder" {
			t.Errorf("a name two accounts share: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a contact is named by name or address and told apart by its account or book, a failed search says why, and an agent's ids are not looked up", func(t *testing.T) {
		for value, want := range map[string]string{"anna@example.org": "c1", "anna berg": "c1", "c4": "c4"} {
			params := map[string]string{"id": value}
			if err := resolve(&Resolver{Run: thingLists(), Things: true}, contactCommand, params); err != nil || params["id"] != want {
				t.Errorf("%q: %v, %v", value, params, err)
			}
		}
		var e *Error
		err := resolve(&Resolver{Run: thingLists(), Things: true}, contactCommand, map[string]string{"id": "Dan Berg"})
		if !errors.As(err, &e) || e.Param != "id" || !strings.Contains(e.Msg, "me@example.org") || !strings.Contains(e.Msg, "me@example.net") {
			t.Errorf("two Dan Berg: %v", err)
		}
		if err := resolve(&Resolver{Run: thingLists(), Things: true}, contactCommand, map[string]string{"id": "Nobody"}); !errors.As(err, &e) {
			t.Errorf("nobody: %v", err)
		}
		err = resolve(&Resolver{Run: thingLists(), Things: true}, contactCommand, map[string]string{"id": "Bo Ek"})
		if !errors.As(err, &e) || !strings.Contains(e.Msg, "Friends") || !strings.Contains(e.Msg, "Club") || strings.Contains(e.Msg, "(, ") {
			t.Errorf("two Bo Ek: %v", err)
		}
		err = resolve(&Resolver{Run: &failingSearch{}, Things: true}, contactCommand, map[string]string{"id": "Bo Ek"})
		if !errors.As(err, &e) || !strings.Contains(e.Msg, "the store is busy") {
			t.Errorf("a failed search: %v", err)
		}
		agent := thingLists()
		params := map[string]string{"id": "k1"}
		if err := resolve(&Resolver{Run: agent}, contactCommand, params); err != nil || params["id"] != "k1" || len(agent.asked) != 0 {
			t.Errorf("%v, %v, asked %v", params, err, agent.asked)
		}
	}) {
		return
	}
	if !t.Run("an event is named by its title and day, a series by its title is the whole series, and a title several share is refused naming their days", func(t *testing.T) {
		params := map[string]string{"id": "beer"}
		if err := resolve(&Resolver{Run: thingLists(), Things: true}, eventCommand, params); err != nil || params["id"] != "e1" {
			t.Errorf("beer: %v, %v", params, err)
		}
		var e *Error
		err := resolve(&Resolver{Run: thingLists(), Things: true}, eventCommand, map[string]string{"id": "OF"})
		if !errors.As(err, &e) || !strings.Contains(e.Msg, "2026-12-14") || !strings.Contains(e.Msg, "2026-12-21") {
			t.Errorf("two OF: %v", err)
		}
		params = map[string]string{"id": "OF 2026-12-14"}
		if err := resolve(&Resolver{Run: thingLists(), Things: true}, eventCommand, params); err != nil || params["id"] != "e2" || params["occurrence"] != "20261214T173000Z" {
			t.Errorf("OF on the 14th: %v, %v", params, err)
		}
		l := thingLists()
		l.payload["calendar.search"] = `{"events":[{"id":"e2","calendar":"k1","start":"2026-12-14T17:30:00Z","title":"Standup","series":true,"occurrence":"20261214T173000Z"}]}`
		params = map[string]string{"id": "standup"}
		if err := resolve(&Resolver{Run: l, Things: true}, eventCommand, params); err != nil || params["id"] != "e2" || params["occurrence"] != "" {
			t.Errorf("a series by its title: %v, %v", params, err)
		}
		params = map[string]string{"id": "e9"}
		if err := resolve(&Resolver{Run: thingLists(), Things: true}, eventCommand, params); err != nil || params["id"] != "e9" {
			t.Errorf("an id: %v, %v", params, err)
		}
	}) {
		return
	}
}
