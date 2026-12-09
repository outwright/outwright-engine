// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// A command's help lists its own options, by their names at the command line, and runs nothing.
func TestACommandsHelpListsItsOptions(t *testing.T) {
	for _, args := range [][]string{{"help", "contacts", "edit"}, {"contacts", "edit", "--help"}, {"contacts", "edit", "-h"}} {
		f := presenting()
		code, out, errOut := runCLI(t, f, args...)
		if code != exitDone || len(f.sent) != 0 {
			t.Errorf("%v: exit %d, sent %v, stderr %q", args, code, f.sent, errOut)
			continue
		}
		for _, option := range []string{"--first-name", "--phone"} {
			if !strings.Contains(out, option) {
				t.Errorf("%v: %s not listed", args, option)
			}
		}
		if strings.Contains(out, "given_name") || strings.Contains(out, "mail.mark") || strings.Contains(out, "search") {
			t.Errorf("%v: more than the command's own options", args)
		}
	}
}

// paging is a daemon whose search answers page n of three, each but the last with the next cursor.
func paging() *fakeConn {
	f := presenting()
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		page := 1
		if req.Cursor != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(req.Cursor, "c"))
		}
		e := protocol.Event{Type: protocol.TypeResult, Answer: "1 message. More remain.",
			Payload: json.RawMessage(`{"messages":[{"id":"m` + strconv.Itoa(page) + `","date":"2026-11-18T09:00:00Z","subject":"Page ` + strconv.Itoa(page) + `"}]}`)}
		if page < 3 {
			e.Next = "c" + strconv.Itoa(page+1)
		}
		return e
	}
	return f
}

// A list prints every page, in order, as one list counted whole; --limit stops it after the first
// page, which it sizes; no next page is offered.
func TestAListPrintsEveryPage(t *testing.T) {
	f := paging()
	code, out, errOut := runCLI(t, f, "search", "invoice")
	if code != exitDone || len(f.sent) != 3 {
		t.Fatalf("exit %d, sent %d, stderr %q", code, len(f.sent), errOut)
	}
	for i, want := range []string{"", "c2", "c3"} {
		if f.sent[i].Cursor != want || f.sent[i].Params["query"] != "invoice" {
			t.Errorf("request %d: %+v", i, f.sent[i])
		}
	}
	first, second, third := strings.Index(out, "m1"), strings.Index(out, "m2"), strings.Index(out, "m3")
	if first < 0 || second < first || third < second || !strings.Contains(out, "3 messages.") || strings.Contains(out, "More remain") {
		t.Errorf("stdout %q", out)
	}
	if strings.Contains(errOut, "More:") || strings.Contains(errOut, "--page") {
		t.Errorf("stderr %q", errOut)
	}
	f = paging()
	if _, out, _ := runCLI(t, f, "search", "invoice", "--limit", "1"); len(f.sent) != 1 || f.sent[0].Params["limit"] != "1" || strings.Contains(out, "m2") {
		t.Errorf("--limit 1: sent %d, %q", len(f.sent), out)
	}
}

// failing is a daemon that fails every command with a code, a command to use instead and a param.
func failing() *fakeConn {
	f := presenting()
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, Code: "has_guests", Msg: "it has guests", Use: "contacts.update", Param: "given_name"}
	}
	return f
}

// Without --json an error carries no protocol code; with it, the error is JSON with every field.
func TestAnErrorIsWordsOrJSON(t *testing.T) {
	_, _, errOut := runCLI(t, failing(), "mark", "12", "--read")
	if strings.Contains(errOut, "has_guests") {
		t.Errorf("stderr %q", errOut)
	}
	code, _, errOut := runCLI(t, failing(), "--json", "mark", "12", "--read")
	lines := strings.Split(strings.TrimSpace(errOut), "\n")
	var got protocol.Event
	if code != exitFailed || json.Unmarshal([]byte(lines[len(lines)-1]), &got) != nil || got.Code != "has_guests" || got.Use != "contacts.update" || got.Param != "given_name" {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// An error's command and param are said in the command line's terms: the command's path and the
// param's option.
func TestAnErrorsPointersAreTheCommandLines(t *testing.T) {
	cat, _ := presenting().Catalog(context.Background())
	if got := commandPath(cat, "contacts.update"); got != "outwright contacts edit" {
		t.Errorf("command %q", got)
	}
	if got := commandPath(cat, "accounts.list"); got != "" {
		t.Errorf("a command without a path: %q", got)
	}
	if got := paramOption(cat, "contacts.update", "given_name"); got != "--first-name" {
		t.Errorf("param %q", got)
	}
	if got := paramOption(cat, "mail.search", "query"); got != "query" {
		t.Errorf("a positional param: %q", got)
	}
}

// The daemon's jobs are under daemon, and the top level has no jobs, attach or cancel of its own.
func TestJobsAreTheDaemons(t *testing.T) {
	for _, args := range [][]string{{"daemon", "jobs"}, {"daemon", "attach", "j1"}, {"daemon", "cancel", "j1"}} {
		_, _, _, modes := runCLIModes(t, newFake(), args...)
		if len(modes) != 1 || modes[0] != dialJobControl {
			t.Errorf("%v dialed %v", args, modes)
		}
	}
	for _, args := range [][]string{{"jobs"}, {"attach", "j1"}, {"cancel", "j1"}} {
		if code, _, _ := runCLI(t, newFake(), args...); code != exitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// A list beside other lists in its answer (a server search's messages beside its accounts) is the
// one printed whole, whichever the answer names first.
func TestTheListIsTheAnswersOwn(t *testing.T) {
	for range 20 {
		f := presenting()
		f.answer = func(req protocol.CommandRequest) protocol.Event {
			page := 1
			if req.Cursor != "" {
				page, _ = strconv.Atoi(strings.TrimPrefix(req.Cursor, "c"))
			}
			e := protocol.Event{Type: protocol.TypeResult, Answer: "1 message.",
				Payload: json.RawMessage(`{"timed_out":["a1","a2"],"failed":[],"messages":[{"id":"m` + strconv.Itoa(page) + `","subject":"x"}]}`)}
			if page < 3 {
				e.Next = "c" + strconv.Itoa(page+1)
			}
			return e
		}
		_, out, _ := runCLI(t, f, "search", "invoice")
		if len(f.sent) != 3 || !strings.Contains(out, "m3") || !strings.Contains(out, "3 messages.") {
			t.Fatalf("sent %d: %q", len(f.sent), out)
		}
	}
}

// --limit n prints n rows, from as many pages as it takes.
func TestALimitTakesAsManyPagesAsItNeeds(t *testing.T) {
	f := paging()
	_, out, _ := runCLI(t, f, "search", "invoice", "--limit", "2")
	if len(f.sent) != 2 || !strings.Contains(out, "m2") || strings.Contains(out, "m3") {
		t.Errorf("sent %d: %q", len(f.sent), out)
	}
}
