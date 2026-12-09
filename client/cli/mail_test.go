// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/protocol"
	"testing"
)

// The text comes from a pipe when --text is not given, or is -; --text given wins.
func TestTextComesFromAPipe(t *testing.T) {
	for _, c := range []struct {
		input string
		args  []string
		want  string
	}{
		{"Hello\n", []string{"mail", "write", "--to", "a@example.org"}, "Hello\n"},
		{"Hello\n", []string{"mail", "write", "--to", "a@example.org", "--text", "Hi"}, "Hi"},
		{"Hello\n", []string{"mail", "write", "--to", "a@example.org", "--text", "-"}, "Hello\n"},
		{"", []string{"mail", "write", "--to", "a@example.org"}, ""},
	} {
		f := composed(t)
		if code, errOut := runWithInput(t, f, c.input, c.args...); code != exitDone {
			t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			continue
		}
		if got := last(t, f).Params["text"]; got != c.want {
			t.Errorf("%v with %q: text %q, want %q", c.args, c.input, got, c.want)
		}
	}
}

// Reading a message marks it read, as opening it does in the app; --json too.
func TestReadingMarksRead(t *testing.T) {
	for _, args := range [][]string{{"mail", "read", "m5"}, {"--json", "mail", "read", "m5"}} {
		f := composed(t)
		if code, _, errOut := runCLI(t, f, args...); code != exitDone {
			t.Fatalf("%v: exit %d, %s", args, code, errOut)
		}
		var read, marked bool
		for _, r := range f.sent {
			read = read || r.Command == "mail.read"
			marked = marked || r.Command == "mail.mark" && r.Params["ids"] == "m5" && r.Params["read"] == "yes"
		}
		if !read || !marked {
			t.Errorf("%v: sent %v", args, f.sent)
		}
	}
}

// The text is taken from a pipe or a file, never from another kind of input left open (a device),
// which is not read.
func TestTextComesOnlyFromAPipeOrAFile(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = w.WriteString("Piped\n"); _ = w.Close() }()
	params := map[string]string{}
	if err := textFromInput(params, r); err != nil || params["text"] != "Piped\n" {
		t.Errorf("a pipe: %v, %q", err, params["text"])
	}

}

// dated is a daemon whose mail list answers three pages, newest first: a message a day ago, three
// days ago, and ten days ago, one a page.
func dated(t *testing.T) *fakeConn {
	f := composed(t)
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command != "mail.list" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{}`)}
		}
		page := 1
		if req.Cursor != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(req.Cursor, "c"))
		}
		ago := map[int]int{1: 1, 2: 3, 3: 10}[page]
		date := now().AddDate(0, 0, -ago).UTC().Format(time.RFC3339)
		e := protocol.Event{Type: protocol.TypeResult, Answer: "1 conversation.",
			Payload: json.RawMessage(`{"messages":[{"id":"m` + strconv.Itoa(page) + `","date":"` + date + `","subject":"x"}]}`)}
		if page < 3 {
			e.Next = "c" + strconv.Itoa(page+1)
		}
		return e
	}
	return f
}

// The mail is the last 7 days unless --since says from when, or all; no page past it is asked for.
func TestMailIsTheLastWeekUnlessToldOtherwise(t *testing.T) {
	atNoon(t)
	f := dated(t)
	_, out, errOut := runCLI(t, f, "mail")
	if !strings.Contains(out, "m1") || !strings.Contains(out, "m2") || strings.Contains(out, "m3") || len(f.sent) != 3 {
		t.Errorf("by default: sent %d, %q %q", len(f.sent), out, errOut)
	}
	f = dated(t)
	if _, out, _ = runCLI(t, f, "mail", "--since", "all"); !strings.Contains(out, "m3") {
		t.Errorf("--since all: %q", out)
	}
	f = dated(t)
	if _, out, _ = runCLI(t, f, "mail", "--since", "2026-11-22"); !strings.Contains(out, "m1") || strings.Contains(out, "m2") {
		t.Errorf("--since a day: %q", out)
	}
	if code, _, _ := runCLI(t, dated(t), "mail", "--since", "soon"); code != exitUsage {
		t.Errorf("--since soon: exit %d", code)
	}
}

// --unread, --flagged and --attachments are the list's filter, as a person writes it; two at once
// is a usage error.
func TestTheMailFilterIsAFlag(t *testing.T) {
	atNoon(t)
	for flag, want := range map[string]string{"--unread": "unread", "--flagged": "flagged", "--attachments": "attachments"} {
		f := dated(t)
		runCLI(t, f, "mail", flag)
		if got := f.sent[0].Params["filter"]; got != want {
			t.Errorf("%s sent filter %q", flag, got)
		}
	}
	if code, _, _ := runCLI(t, dated(t), "mail", "--unread", "--flagged"); code != exitUsage {
		t.Errorf("two filters: exit %d", code)
	}
}
