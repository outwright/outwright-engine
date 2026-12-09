// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// A search over thousands of messages (5,000; 1,000 under -race, still ten pages) reaches an
// agent in pages within the budget, each message once.
func TestASearchOverManyMessagesStaysWithinTheBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("syncs thousands of messages")
	}
	total := 5000
	if raceDetector {
		total = 1000
	}
	body := strings.Repeat("The quarterly figures are in, and the numbers look better than last time. ", 4)
	imap, smtp := servers(t)
	for i := range total {
		imap.Deliver(letter("Bo Ek <bo@example.org>", fmt.Sprintf("Report %d on the quarterly figures and what follows", i),
			fmt.Sprintf("r%d@example.org", i), body, 1+i/100), "INBOX")
	}
	d := start(t, imap, smtp, false)
	cs := connectWith(t, d.Client, registered())
	seen := map[string]bool{}
	cursor := ""
	for page := 0; ; page++ {
		if page > total {
			t.Fatal("the pages never end")
		}
		args := map[string]any{"query": "folder:inbox", "limit": 100}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, cs, "find_mail", args)
		if n := len(text(res)); n > answerBudget {
			t.Fatalf("page %d is %d characters, over the budget", page, n)
		}
		var p searchPage
		structured(t, res, &p)
		for _, m := range p.Result.Messages {
			if seen[m.ID] {
				t.Fatalf("%s twice", m.ID)
			}
			seen[m.ID] = true
		}
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if len(seen) != total {
		t.Fatalf("%d of %d messages reached the agent", len(seen), total)
	}
}

// A 5 MB message is read in pages within the budget: its text cut into pieces that join up, the
// cursor leading from each piece to the next.
func TestAFiveMegabyteMessageIsReadWithinTheBudget(t *testing.T) {
	var body strings.Builder
	for i := 0; body.Len() < 5<<20; i++ {
		fmt.Fprintf(&body, "Line %07d of a very long message, with ünïcode in it so cuts fall inside characters.\r\n", i)
	}
	imap, smtp := servers(t)
	imap.Deliver(letter("Bo Ek <bo@example.org>", "The big one", "big@example.org", body.String(), 1), "INBOX")
	d := start(t, imap, smtp, false)
	cs := connectWith(t, d.Client, registered())
	var found searchPage
	structured(t, call(t, cs, "find_mail", map[string]any{"query": "subject:big"}), &found)
	if len(found.Result.Messages) != 1 {
		t.Fatalf("found %+v", found.Result.Messages)
	}
	var joined strings.Builder
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > 1000 {
			t.Fatal("the pages never end")
		}
		args := map[string]any{"id": found.Result.Messages[0].ID}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, cs, "read_mail", args)
		if n := len(text(res)); n > answerBudget {
			t.Fatalf("page %d is %d characters, over the budget", pages, n)
		}
		var p readPage
		structured(t, res, &p)
		if len(p.Result.Messages) != 1 {
			t.Fatalf("page %d: %d messages", pages, len(p.Result.Messages))
		}
		joined.WriteString(unframe(t, p.Result.Messages[0].Text))
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	want := strings.ReplaceAll(body.String(), "\r\n", "\n")
	got := strings.ReplaceAll(joined.String(), "\r\n", "\n")
	if pages < 2 || len(got) < 1<<20-100 || !strings.HasPrefix(want, strings.TrimRight(got, "\n")) {
		t.Fatalf("%d pages joined into %d bytes, not the message's text from its start", pages, len(got))
	}
}

// Of two lists the same size, the one cut into pages is always the same (the first by name),
// so a cursor from one page fits the next.
func TestTheListPagedIsTheSameEveryTime(t *testing.T) {
	for range 50 {
		items, _, ok := list(map[string]any{"b": []any{"x", "y"}, "a": []any{"p", "q"}})
		if !ok || items[0] != "p" {
			t.Fatalf("paged %v", items)
		}
	}
}

// A page's cursor goes on only for the tool and the arguments that gave it: given with another
// query, or garbled, it is refused, not read as the end of the results (#160).
func TestAPageCursorForOtherArgumentsIsRefused(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"mail.search": {Type: protocol.TypeResult, JobID: "j1", Answer: "1 message.", Next: "s1.page2",
			Payload: json.RawMessage(`{"messages":[{"id":"m1"}]}`)},
	})
	first := call(t, cs, "find_mail", map[string]any{"query": "invoice"})
	var page struct {
		Next string `json:"next"`
	}
	structured(t, first, &page)
	if page.Next == "" {
		t.Fatal("no next page")
	}
	for _, args := range []map[string]any{
		{"query": "receipt", "cursor": page.Next},
		{"query": "invoice", "account": "anna@example.org", "cursor": page.Next},
		{"query": "invoice", "cursor": "mcp1.garbled!"},
	} {
		if res := call(t, cs, "find_mail", args); !res.IsError {
			t.Errorf("%v answered %s", args, text(res))
		}
	}
	if s := d.sentTo("mail.search"); len(s) != 1 {
		t.Errorf("a refused cursor reached the daemon: %v", s)
	}
	if res := call(t, cs, "find_mail", map[string]any{"query": "invoice", "cursor": page.Next}); res.IsError {
		t.Fatalf("the same call: %s", text(res))
	}
	if s := d.sentTo("mail.search"); len(s) != 2 || s[1].Cursor != "s1.page2" {
		t.Errorf("the next page asked %v", s)
	}
}
