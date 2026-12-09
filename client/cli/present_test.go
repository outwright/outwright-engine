// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// presenting is a daemon whose catalog uses every presentation field, and whose lists answer two
// accounts, three folders (two named Archive) and a calendar.
func presenting() *fakeConn {
	read := protocol.ClassRead
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{
		{Name: "mail.mark", CLIPath: "mark", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "ids", Kind: protocol.KindIDs, Required: true, Positional: 1},
			{Name: "read", Kind: protocol.KindBool, CLIOff: "unread"},
			{Name: "flagged", Kind: protocol.KindBool, CLIName: "flag", CLIOff: "unflag"},
		}},
		{Name: "mail.search", CLIPath: "search", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "query", Kind: protocol.KindQuery, Positional: 1},
			{Name: "server", Kind: protocol.KindBool, CLIName: "on-server"},
			{Name: "limit", Kind: protocol.KindInt},
		}},
		{Name: "mail.write", CLIPath: "write", Class: protocol.ClassSend, Available: true,
			CLIAliases: []protocol.CLIAlias{{Path: "reply", Params: map[string]string{"kind": "reply"}},
				{Path: "send", Params: map[string]string{"send": protocol.BoolYes}}},
			Params: []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Choices: []string{"new", "reply"}},
				{Name: "id", Kind: protocol.KindID, Positional: 1},
				{Name: "to", Kind: protocol.KindString},
				{Name: "send", Kind: protocol.KindBool},
				{Name: "whole", Kind: protocol.KindBool, CLIHidden: true},
			}},
		{Name: "contacts.update", CLIPath: "contacts edit", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1},
			{Name: "phones", Kind: protocol.KindString, CLIName: "phone", Repeat: true},
			{Name: "given_name", Kind: protocol.KindString, CLIName: "first-name"},
		}},
		{Name: "contacts.resolve", CLIPath: "contacts resolve", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1},
			{Name: "keep", Kind: protocol.KindString, Required: true, Choices: []string{"mine", "theirs"},
				CLIChoices: map[string]string{"server": "theirs"}},
		}},
		{Name: "accounts.check", CLIPath: "accounts check", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount},
		}},
		{Name: "mail.move", CLIPath: "move", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "ids", Kind: protocol.KindIDs, Required: true, Positional: 1},
			{Name: "folder", Kind: protocol.KindID, CLIName: "to", Of: protocol.OfFolder},
			{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount},
		}},
		{Name: "calendar.create", CLIPath: "event new", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "calendar", Kind: protocol.KindID, Of: protocol.OfCalendar},
			{Name: "title", Kind: protocol.KindString, Required: true, Positional: 1},
			{Name: "start", Kind: protocol.KindDate},
			{Name: "reminder", Kind: protocol.KindInt, Unit: protocol.UnitMinutes},
		}},
		{Name: "accounts.list", Class: read, Read: true, Available: true},
		{Name: "mail.folders", Class: read, Read: true, Available: true, Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		{Name: "calendar.list", Class: read, Read: true, Available: true},
		{Name: "calendar.events", CLIPath: "events", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "calendars", Kind: protocol.KindString, CLIName: "calendar", Repeat: true, Of: protocol.OfCalendar},
		}},
	}})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		lists := map[string]string{
			"accounts.list": `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Home","address":"me@example.net"}]}`,
			"mail.folders": `{"folders":[{"id":"f1","account":"a1","name":"Archive","path":"Archive"},` +
				`{"id":"f2","account":"a2","name":"Archive","path":"Archive"},{"id":"f3","account":"a1","name":"Receipts","path":"Money/Receipts"}]}`,
			"calendar.list": `{"calendars":[{"id":"c1","account":"a1","name":"Work"},{"id":"c2","account":"a2","name":"Home"}]}`,
		}
		if list, ok := lists[req.Command]; ok {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(list)}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done."}
	}
	return f
}

// last is the request the CLI sent for the command it ran, after any lists it read to resolve names.
func last(t *testing.T, f *fakeConn) protocol.CommandRequest {
	t.Helper()
	if len(f.sent) == 0 {
		t.Fatal("nothing sent")
	}
	return f.sent[len(f.sent)-1]
}

func TestTheCommandLineReadsAsAPersonWritesIt(t *testing.T) {
	atNoon(t)
	for _, c := range []struct {
		args    []string
		command string
		params  map[string]string
	}{
		{[]string{"mark", "12", "13", "--read"}, "mail.mark", map[string]string{"ids": "12,13", "read": "yes"}},
		{[]string{"mark", "12", "--unread"}, "mail.mark", map[string]string{"ids": "12", "read": "no"}},
		{[]string{"mark", "12", "--read", "no"}, "mail.mark", map[string]string{"ids": "12", "read": "no"}},
		{[]string{"mark", "12", "--no-read"}, "mail.mark", map[string]string{"ids": "12", "read": "no"}},
		{[]string{"mark", "12", "--flag"}, "mail.mark", map[string]string{"ids": "12", "flagged": "yes"}},
		{[]string{"mark", "12", "--unflag"}, "mail.mark", map[string]string{"ids": "12", "flagged": "no"}},
		{[]string{"search", "from:bo", "invoice", "--on-server"}, "mail.search", map[string]string{"query": "from:bo invoice", "server": "yes"}},
		{[]string{"reply", "7", "--to", "a@example.org"}, "mail.write", map[string]string{"kind": "reply", "id": "7", "to": "a@example.org"}},
		{[]string{"send", "--to", "a@example.org"}, "mail.write", map[string]string{"send": "yes", "to": "a@example.org"}},
		{[]string{"contacts", "edit", "c1", "--phone", "1", "--phone", "2", "--first-name", "Anna"}, "contacts.update",
			map[string]string{"id": "c1", "phones": "1,2", "given_name": "Anna"}},
		{[]string{"contacts", "resolve", "c1", "--keep", "server"}, "contacts.resolve", map[string]string{"id": "c1", "keep": "theirs"}},
		{[]string{"contacts", "resolve", "c1", "--keep", "mine"}, "contacts.resolve", map[string]string{"id": "c1", "keep": "mine"}},
		{[]string{"accounts", "check", "me@example.net"}, "accounts.check", map[string]string{"id": "a2"}},
		{[]string{"accounts", "check", "work"}, "accounts.check", map[string]string{"id": "a1"}},
		{[]string{"accounts", "check", "a2"}, "accounts.check", map[string]string{"id": "a2"}},
		{[]string{"move", "12", "--to", "receipts"}, "mail.move", map[string]string{"ids": "12", "folder": "f3"}},
		{[]string{"move", "12", "--to", "Money/Receipts"}, "mail.move", map[string]string{"ids": "12", "folder": "f3"}},
		{[]string{"move", "12", "--to", "Archive", "--account", "me@example.net"}, "mail.move",
			map[string]string{"ids": "12", "folder": "f2", "account": "a2"}},
		{[]string{"event", "new", "Lunch", "with", "Anna", "--calendar", "Work"}, "calendar.create",
			map[string]string{"title": "Lunch with Anna", "calendar": "c1"}},
		{[]string{"events", "--calendar", "Work", "--calendar", "home"}, "calendar.events", map[string]string{"calendars": "c1,c2"}},
		{[]string{"event", "new", "Lunch", "--start", "friday", "10:00", "--reminder", "1h"}, "calendar.create",
			map[string]string{"title": "Lunch", "start": "2026-11-27T10:00:00", "reminder": "60"}},
		{[]string{"event", "new", "Lunch", "--start", "friday 10:00"}, "calendar.create",
			map[string]string{"title": "Lunch", "start": "2026-11-27T10:00:00"}},
		{[]string{"event", "new", "Lunch", "--start", "tomorrow"}, "calendar.create",
			map[string]string{"title": "Lunch", "start": "2026-11-25"}},
	} {
		f := presenting()
		code, _, errOut := runCLI(t, f, c.args...)
		if code != exitDone {
			t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			continue
		}
		if got := last(t, f); got.Command != c.command || !maps.Equal(got.Params, c.params) {
			t.Errorf("%v: sent %s %v, want %s %v", c.args, got.Command, got.Params, c.command, c.params)
		}
	}
}

// atNoon sets the command line's clock to Tuesday 24 November 2026 at noon in Stockholm.
func atNoon(t *testing.T) {
	t.Helper()
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Fatal(err)
	}
	was := now
	now = func() time.Time { return time.Date(2026, 11, 24, 12, 0, 0, 0, stockholm) }
	t.Cleanup(func() { now = was })
}

// What the command line does not take is a usage error, and nothing runs.
func TestTheCommandLineRefusesWhatItDoesNotTake(t *testing.T) {
	atNoon(t)
	for _, args := range [][]string{
		{"contacts", "resolve", "c1", "c2", "--keep", "mine"}, // a word with no place left
		{"contacts", "edit", "c1", "--given_name", "Anna"},    // the protocol's name, not the option's
		{"write", "--whole"},                    // an app's own param
		{"move", "12", "--to", "Archive"},       // a name two folders have
		{"move", "12", "--to", "Nowhere"},       // a name no folder has
		{"accounts", "check", "me@example.com"}, // an address no account has
	} {
		f := presenting()
		code, _, errOut := runCLI(t, f, args...)
		ran := 0
		for _, r := range f.sent {
			if r.Command != "accounts.list" && r.Command != "mail.folders" && r.Command != "calendar.list" {
				ran++
			}
		}
		if code != exitUsage || ran != 0 || errOut == "" {
			t.Errorf("%v: exit %d, ran %d, stderr %q", args, code, ran, errOut)
		}
	}
}
