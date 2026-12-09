// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package names

import (
	"context"
	"encoding/json"
	"errors"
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

// An empty value is no name: it is left for the daemon, which takes it as nothing chosen (the
// default, or all), and no list is read for it.
func TestAnEmptyValueIsLeftAsItIs(t *testing.T) {
	l := newLists()
	r := Resolver{Run: l}
	params := map[string]string{"account": "", "folder": "", "calendars": ""}
	if err := r.Resolve(context.Background(), command, params); err != nil {
		t.Fatal(err)
	}
	if params["account"] != "" || params["folder"] != "" || params["calendars"] != "" || len(l.asked) != 0 {
		t.Errorf("params %v, asked %v", params, l.asked)
	}
}

// A folder named alongside an account is the one in that account; without it, a name two
// accounts share is refused for its param.
func TestAFolderIsLookedForInItsAccount(t *testing.T) {
	r := Resolver{Run: newLists()}
	params := map[string]string{"account": "me@example.net", "folder": "receipts"}
	if err := r.Resolve(context.Background(), command, params); err != nil || params["account"] != "a2" || params["folder"] != "f2" {
		t.Fatalf("params %v, %v", params, err)
	}
	var e *Error
	if err := r.Resolve(context.Background(), command, map[string]string{"folder": "Receipts"}); !errors.As(err, &e) || e.Param != "folder" {
		t.Errorf("err %v", err)
	}
}

// A list already read elsewhere is given to the resolver, which then does not read it again.
func TestAListGivenIsNotReadAgain(t *testing.T) {
	l := newLists()
	r := Resolver{Run: l}
	r.Know(protocol.OfAccount, json.RawMessage(l.payload["accounts.list"]))
	params := map[string]string{"account": "Home"}
	if err := r.Resolve(context.Background(), command, params); err != nil || params["account"] != "a2" || l.asked["accounts.list"] != 0 {
		t.Errorf("params %v, %v, asked %v", params, err, l.asked)
	}
}

// With numbers on, as at the command line, an account is also its number in the list of accounts
// and its initials; a number past the list names nothing. Without them, as for an agent, a number
// is no account.
func TestAnAccountIsItsNumberOrItsInitials(t *testing.T) {
	l := newLists()
	l.payload["accounts.list"] = `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Home","initials":"HM","address":"me@example.net"}]}`
	for value, want := range map[string]string{"1": "a1", "2": "a2", "hm": "a2"} {
		r := Resolver{Run: l, Numbers: true}
		params := map[string]string{"account": value}
		if err := r.Resolve(context.Background(), command, params); err != nil || params["account"] != want {
			t.Errorf("%q: params %v, %v", value, params, err)
		}
	}
	for _, value := range []string{"0", "3", "-1"} {
		r := Resolver{Run: l, Numbers: true}
		if err := r.Resolve(context.Background(), command, map[string]string{"account": value}); err == nil {
			t.Errorf("%q named an account", value)
		}
	}
	r := Resolver{Run: l}
	if err := r.Resolve(context.Background(), command, map[string]string{"account": "1"}); err == nil {
		t.Error("a number named an account without numbers on")
	}
}

// A number is the account at that place in the list, as a person reads it off the table, even
// where another account is called by that number.
func TestANumberIsThePlaceBeforeAName(t *testing.T) {
	l := newLists()
	l.payload["accounts.list"] = `{"accounts":[{"id":"a1","name":"2","address":"me@example.org"},{"id":"a2","name":"Home","address":"me@example.net"}]}`
	r := Resolver{Run: l, Numbers: true}
	params := map[string]string{"account": "2"}
	if err := r.Resolve(context.Background(), command, params); err != nil || params["account"] != "a2" {
		t.Errorf("params %v, %v", params, err)
	}
}
