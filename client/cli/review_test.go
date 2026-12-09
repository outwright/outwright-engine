// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// A secret being chosen is asked twice and taken only when both match; nothing runs otherwise.
func TestAChosenSecretIsAskedTwice(t *testing.T) {
	cat := protocol.Catalog{Commands: []protocol.Command{{Name: "keys.export", CLIPath: "keys export", Class: protocol.ClassAccounts,
		Available: true, Params: []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Secret: true, Required: true, Twice: true}}}}}
	f := newFakeWith(cat)
	if code, errOut := runWithInput(t, f, "horse battery\nhorse battery\n", "keys", "export"); code != exitDone || len(f.sent) != 1 ||
		f.sent[0].Params["passphrase"] != "horse battery" {
		t.Fatalf("exit %d, sent %v, %s", code, f.sent, errOut)
	}
	f = newFakeWith(cat)
	if code, _ := runWithInput(t, f, "horse battery\nhorse batery\n", "keys", "export"); code == exitDone || len(f.sent) != 0 {
		t.Errorf("a mismatch: exit %d, sent %v", code, f.sent)
	}
}

// An option for a param an alias fixes is a usage error, never silently overridden.
func TestAnAliasesFixedParamIsNotGivenAgain(t *testing.T) {
	for _, args := range [][]string{{"send", "--to", "a@example.org", "--no-send"}, {"reply", "7", "--kind", "new"}} {
		f := presenting()
		if code, _, _ := runCLI(t, f, args...); code != exitUsage || len(f.sent) != 0 {
			t.Errorf("%v: exit %d, sent %v", args, code, f.sent)
		}
	}
}

// A day and its time joined to the option with = take the time too.
func TestADayWithEqualsTakesItsTime(t *testing.T) {
	atNoon(t)
	f := presenting()
	if code, _, errOut := runCLI(t, f, "event", "new", "Lunch", "--start=friday", "10:00"); code != exitDone {
		t.Fatalf("exit %d, %s", code, errOut)
	}
	if p := last(t, f).Params; p["title"] != "Lunch" || p["start"] != "2026-11-27T10:00:00" {
		t.Errorf("sent %v", p)
	}
}

// Names someone else gave (a server's folders, a shared calendar) reach the terminal on one line,
// and two things with one name are listed with what tells them apart.
func TestAmbiguousNamesAreListedSafely(t *testing.T) {
	f := presenting()
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "mail.folders" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"folders":[{"id":"f1","account":"a1","name":"Team\u001b]0;evil\u0007","path":"Team\u001b]0;evil\u0007"},` +
					`{"id":"f2","account":"a1","name":"Team\u001b]0;evil\u0007","path":"Old/Team\u001b]0;evil\u0007"}]}`)}
		}
		return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"accounts":[]}`)}
	}
	code, _, errOut := runCLI(t, f, "move", "12", "--to", "Team\x1b]0;evil\x07")
	if code != exitUsage || strings.ContainsAny(errOut, "\x1b\x07") || !strings.Contains(errOut, "f1") || !strings.Contains(errOut, "f2") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// A repeated option may name a thing whose name holds a comma.
func TestANameWithACommaIsOneName(t *testing.T) {
	f := presenting()
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "calendar.list" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"calendars":[{"id":"c9","account":"a1","name":"Bills, 2026"}]}`)}
		}
		return inner(req)
	}
	if code, _, errOut := runCLI(t, f, "events", "--calendar", "Bills, 2026"); code != exitDone || last(t, f).Params["calendars"] != "c9" {
		t.Errorf("exit %d, sent %v, %s", code, last(t, f).Params, errOut)
	}
}

// A param given as a word is said by its name when it is at fault.
func TestAWordsParamIsNamed(t *testing.T) {
	cat, _ := presenting().Catalog(t.Context())
	if got := paramOption(cat, "calendar.create", "title"); got != "title" {
		t.Errorf("%q", got)
	}
}
