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

// A contact is named by its name or an address, any case; an id stays as it is. A name two
// contacts share is refused, naming each with its account, and a name of none says so.
func TestAContactIsNamedByNameOrAddress(t *testing.T) {
	for value, want := range map[string]string{"anna@example.org": "c1", "anna berg": "c1", "c4": "c4"} {
		params := map[string]string{"id": value}
		if err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), contactCommand, params); err != nil || params["id"] != want {
			t.Errorf("%q: %v, %v", value, params, err)
		}
	}
	var e *Error
	err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), contactCommand, map[string]string{"id": "Dan Berg"})
	if !errors.As(err, &e) || e.Param != "id" || !strings.Contains(e.Msg, "me@example.org") || !strings.Contains(e.Msg, "me@example.net") {
		t.Errorf("two Dan Berg: %v", err)
	}
	if err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), contactCommand, map[string]string{"id": "Nobody"}); !errors.As(err, &e) {
		t.Errorf("nobody: %v", err)
	}
}

// An event is named by its title, or its title and day; a title several events share is refused,
// naming their days. A day names that day's occurrence of a series, which is given too.
func TestAnEventIsNamedByTitleAndDay(t *testing.T) {
	params := map[string]string{"id": "beer"}
	if err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), eventCommand, params); err != nil || params["id"] != "e1" {
		t.Errorf("beer: %v, %v", params, err)
	}
	var e *Error
	err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), eventCommand, map[string]string{"id": "OF"})
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "2026-12-14") || !strings.Contains(e.Msg, "2026-12-21") {
		t.Errorf("two OF: %v", err)
	}
	params = map[string]string{"id": "OF 2026-12-14"}
	if err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), eventCommand, params); err != nil ||
		params["id"] != "e2" || params["occurrence"] != "20261214T173000Z" {
		t.Errorf("OF on the 14th: %v, %v", params, err)
	}
	// A series named by its title alone is the whole series, not its next occurrence.
	l := thingLists()
	l.payload["calendar.search"] = `{"events":[{"id":"e2","calendar":"k1","start":"2026-12-14T17:30:00Z","title":"Standup","series":true,"occurrence":"20261214T173000Z"}]}`
	params = map[string]string{"id": "standup"}
	if err := (&Resolver{Run: l, Things: true}).Resolve(context.Background(), eventCommand, params); err != nil || params["id"] != "e2" || params["occurrence"] != "" {
		t.Errorf("a series by its title: %v, %v", params, err)
	}
	params = map[string]string{"id": "e9"}
	if err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), eventCommand, params); err != nil || params["id"] != "e9" {
		t.Errorf("an id: %v, %v", params, err)
	}
}

// An agent gives the ids it was given: nothing is looked up for its contact or event.
func TestAnAgentsIDsAreNotLookedUp(t *testing.T) {
	l := thingLists()
	params := map[string]string{"id": "k1"}
	if err := (&Resolver{Run: l}).Resolve(context.Background(), contactCommand, params); err != nil || params["id"] != "k1" || len(l.asked) != 0 {
		t.Errorf("%v, %v, asked %v", params, err, l.asked)
	}
}

// Two of one name in one account are told apart by their books; a search that fails says why,
// not that nothing is called so.
func TestAContactsNameIsToldApartByItsBook(t *testing.T) {
	var e *Error
	err := (&Resolver{Run: thingLists(), Things: true}).Resolve(context.Background(), contactCommand, map[string]string{"id": "Bo Ek"})
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "Friends") || !strings.Contains(e.Msg, "Club") || strings.Contains(e.Msg, "(, ") {
		t.Errorf("two Bo Ek: %v", err)
	}
	failing := &failingSearch{}
	err = (&Resolver{Run: failing, Things: true}).Resolve(context.Background(), contactCommand, map[string]string{"id": "Bo Ek"})
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "the store is busy") {
		t.Errorf("a failed search: %v", err)
	}
}

// failingSearch fails every search with the daemon's reason.
type failingSearch struct{}

func (failingSearch) Run(context.Context, protocol.CommandRequest, func(protocol.Event)) (protocol.Event, error) {
	return protocol.Event{Type: protocol.TypeError, Code: "contacts.search_failed", Msg: "the store is busy"}, nil
}

var _ = json.Valid
