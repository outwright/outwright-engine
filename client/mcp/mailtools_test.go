// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

// openSession is an agent's session with the open build's tools over a fake daemon answering
// by command.
func openSession(t *testing.T, answers map[string]protocol.Event) (*sdk.ClientSession, *fakeDaemon) {
	t.Helper()
	cat := openCatalog()
	reg := compose.Registry("", "open", nil, nil, nil, nil, nil, nil)
	d := &fakeDaemon{catalog: &cat, answer: func(req protocol.CommandRequest) protocol.Event {
		// Every request is checked as the daemon checks it: its name, its params and their kinds.
		if _, _, err := reg.Resolve(req.Command, req.Params); err != nil {
			t.Errorf("the daemon would refuse %s %v: %v", req.Command, req.Params, err)
			return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: "resolve_failed", Msg: err.Error()}
		}
		if e, ok := answers[req.Command]; ok {
			return e
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done.", Payload: json.RawMessage(`{}`)}
	}}
	return connectWith(t, d, registered()), d
}

func ok(payload string) protocol.Event {
	return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(payload)}
}

// sentTo are the requests the daemon got for a command.
func (f *fakeDaemon) sentTo(command string) []protocol.CommandRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []protocol.CommandRequest
	for _, r := range f.sent {
		if r.Command == command {
			out = append(out, r)
		}
	}
	return out
}

// Is there new mail: how much is unread, and the newest unread of the Inboxes, Focused only as
// the owner has Focused, at most limit of them.
func TestCheckMailCountsAndListsNewestUnread(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"mail.unread_count": ok(`{"unread":3}`),
		"mail.search":       ok(`{"messages":[{"id":"m1","subject":"Hi"},{"id":"m2","subject":"Yo"}]}`),
	})
	var got struct {
		Result struct {
			Unread   int              `json:"unread"`
			Messages []map[string]any `json:"messages"`
		} `json:"result"`
	}
	structured(t, call(t, cs, "check_mail", map[string]any{"limit": 2}), &got)
	if got.Result.Unread != 3 || len(got.Result.Messages) != 2 {
		t.Errorf("answer %+v", got.Result)
	}
	s := d.sentTo("mail.search")
	if len(s) != 1 {
		t.Fatalf("searches %v", s)
	}
	q := s[0].Params["query"]
	for _, key := range []string{"folder:inbox", "is:unread", "is:focused"} {
		if !strings.Contains(q, key) {
			t.Errorf("query %q lacks %s", q, key)
		}
	}
	if s[0].Params["limit"] != "2" {
		t.Errorf("limit %q", s[0].Params["limit"])
	}
}

// No query lists the Inboxes, newest first.
func TestFindMailWithoutAQueryListsTheInboxes(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{"mail.list": ok(`{"rows":[{"id":"m1"}]}`)})
	if res := call(t, cs, "find_mail", map[string]any{}); res.IsError {
		t.Fatal(text(res))
	}
	l := d.sentTo("mail.list")
	if len(l) != 1 || l[0].Params["folder"] != "" {
		t.Errorf("lists %v", l)
	}
}

// A query is the search language, passed as written.
func TestFindMailSearchesInTheLanguage(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "find_mail", map[string]any{"query": `from:bo "quarterly report" is:unread`})
	s := d.sentTo("mail.search")
	if len(s) != 1 || s[0].Params["query"] != `from:bo "quarterly report" is:unread` {
		t.Errorf("searches %v", s)
	}
}

// An account or a folder narrows a search by the language's own keys, quoted; a quote in a value
// cannot open a key of its own.
func TestFindMailNarrowsByAccountAndFolder(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "find_mail", map[string]any{"query": "invoice", "account": "me@example.org", "folder": `Re"ceipts is:read`})
	s := d.sentTo("mail.search")
	if len(s) != 1 || s[0].Params["query"] != `invoice account:"me@example.org" folder:"Receipts is:read"` {
		t.Errorf("searches %v", s)
	}
	call(t, cs, "find_mail", map[string]any{"account": "me@example.org"})
	if s := d.sentTo("mail.search"); len(s) != 2 || s[1].Params["query"] != `account:"me@example.org" folder:inbox` {
		t.Errorf("searches %v", s)
	}
}

// The files of the mail a search finds, and the people mail went to and from.
func TestFindMailShowsFilesAndPeople(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "find_mail", map[string]any{"show": "files", "query": "from:bo"})
	call(t, cs, "find_mail", map[string]any{"show": "people", "limit": 5})
	if f := d.sentTo("mail.files"); len(f) != 1 || f[0].Params["query"] != "from:bo" {
		t.Errorf("files %v", f)
	}
	if p := d.sentTo("mail.people"); len(p) != 1 || p[0].Params["limit"] != "5" {
		t.Errorf("people %v", p)
	}
}

// A conversation's messages, and messages named by id.
func TestFindMailListsAThreadAndNamedMessages(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "find_mail", map[string]any{"thread": "t7"})
	call(t, cs, "find_mail", map[string]any{"ids": []string{"m1", "m2"}})
	if th := d.sentTo("mail.thread"); len(th) != 1 || th[0].Params["thread"] != "t7" {
		t.Errorf("thread %v", th)
	}
	if r := d.sentTo("mail.rows"); len(r) != 1 || r[0].Params["ids"] != "m1,m2" {
		t.Errorf("rows %v", r)
	}
}

// older brings older mail from the servers: a search asks them too, a list fetches first.
func TestFindMailOlderAsksTheServers(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "find_mail", map[string]any{"query": "invoice", "older": true})
	call(t, cs, "find_mail", map[string]any{"folder": "Receipts", "older": true})
	if s := d.sentTo("mail.search"); len(s) != 1 || s[0].Params["server"] != protocol.BoolYes {
		t.Errorf("search %v", s)
	}
	if f := d.sentTo("mail.fetch_older"); len(f) != 1 || f[0].Params["folder"] != "Receipts" {
		t.Errorf("fetch %v", f)
	}
	if l := d.sentTo("mail.list"); len(l) != 1 || l[0].Params["folder"] != "Receipts" {
		t.Errorf("list %v", l)
	}
}

// A long list over every account pages: each page within the budget, the next by cursor, and
// together every row once.
func TestFindMailPagesAcrossAccounts(t *testing.T) {
	var rows []string
	for i := range 400 {
		rows = append(rows, fmt.Sprintf(`{"id":"m%d","account":"a%d","subject":%q}`, i, i%3, strings.Repeat("s", 150)))
	}
	cs, _ := openSession(t, map[string]protocol.Event{"mail.list": ok(`{"rows":[` + strings.Join(rows, ",") + `]}`)})
	seen := map[string]bool{}
	cursor := ""
	for range 50 {
		args := map[string]any{}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, cs, "find_mail", args)
		if len(text(res)) > answerBudget {
			t.Fatalf("a page of %d characters", len(text(res)))
		}
		var page struct {
			Result struct {
				Rows []struct {
					ID string `json:"id"`
				} `json:"rows"`
			} `json:"result"`
			Next string `json:"next"`
		}
		structured(t, res, &page)
		for _, r := range page.Result.Rows {
			if seen[r.ID] {
				t.Fatalf("%s twice", r.ID)
			}
			seen[r.ID] = true
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if len(seen) != 400 {
		t.Errorf("%d of 400 rows", len(seen))
	}
}

// A message reads as text an agent reads (an HTML one as Markdown); its HTML only on request, beside
// the same Markdown text (#184).
func TestReadMailGivesTextNotHTML(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "read_mail", map[string]any{"id": "m1"})
	call(t, cs, "read_mail", map[string]any{"id": "m1", "html": true})
	r := d.sentTo("mail.read")
	if len(r) != 2 || r[0].Params["body"] != "markdown" || r[1].Params["body"] != "markdown+html" || r[0].Params["id"] != "m1" {
		t.Errorf("reads %v", r)
	}
}

// A message's header fields reach an agent only when it asks for them (headers): every field of every
// message would fill its context; its keywords, few, always come.
func TestReadMailGivesHeadersOnlyWhenAsked(t *testing.T) {
	read := protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "1 message.", Payload: json.RawMessage(
		`{"messages":[{"id":"m1","subject":"Hello","keywords":["$Important"],"headers":[{"name":"Received","value":"from a.example.org"}]}]}`)}
	cs, _ := openSession(t, map[string]protocol.Event{"mail.read": read})
	for _, asked := range []bool{false, true} {
		args := map[string]any{"id": "m1"}
		if asked {
			args["headers"] = true
		}
		var page struct {
			Result struct {
				Messages []struct {
					Subject  string            `json:"subject"`
					Keywords []string          `json:"keywords"`
					Headers  []json.RawMessage `json:"headers"`
				} `json:"messages"`
			} `json:"result"`
		}
		structured(t, call(t, cs, "read_mail", args), &page)
		if len(page.Result.Messages) != 1 {
			t.Fatalf("asked %v: messages %+v", asked, page.Result.Messages)
		}
		m := page.Result.Messages[0]
		if !strings.Contains(m.Subject, "Hello") || len(m.Keywords) != 1 || (len(m.Headers) == 1) != asked {
			t.Errorf("asked %v: %+v", asked, m)
		}
	}
}

// A whole conversation reads in one call.
func TestReadMailWholeThread(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "read_mail", map[string]any{"thread": "t7"})
	if r := d.sentTo("mail.read"); len(r) != 1 || r[0].Params["thread"] != "t7" || r[0].Params["id"] != "" {
		t.Errorf("reads %v", r)
	}
}

// One attachment's bytes, by the message and its number.
func TestReadMailAttachmentBytes(t *testing.T) {
	cs, d := openSession(t, nil)
	call(t, cs, "read_mail", map[string]any{"id": "m1", "attachment": 0})
	if a := d.sentTo("mail.attachment"); len(a) != 1 || a[0].Params["id"] != "m1" || a[0].Params["index"] != "0" {
		t.Errorf("attachments %v", a)
	}
	if res := call(t, cs, "read_mail", map[string]any{"thread": "t7", "attachment": 0}); !res.IsError {
		t.Error("an attachment of a thread was asked of the daemon")
	}
}

// Neither a message nor a thread, or both: the agent is told what to give.
func TestReadMailNeedsAMessageOrAThread(t *testing.T) {
	cs, d := openSession(t, nil)
	for _, args := range []map[string]any{{}, {"id": "m1", "thread": "t1"}} {
		if res := call(t, cs, "read_mail", args); !res.IsError || !strings.Contains(text(res), "id") {
			t.Errorf("%v: %s", args, text(res))
		}
	}
	if r := d.sentTo("mail.read"); len(r) != 0 {
		t.Errorf("reads %v", r)
	}
}

// An id of the wrong kind (a thread where a message goes) comes back as the daemon says it,
// naming the param.
func TestAnIdOfTheWrongKindSaysWhichParam(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{"mail.read": {Type: protocol.TypeError, JobID: "j1",
		Code: protocol.CodeResolveFailed, Msg: "no message t7", Param: "id"}})
	res := call(t, cs, "read_mail", map[string]any{"id": "t7"})
	if !res.IsError || !strings.Contains(text(res), `"id"`) {
		t.Errorf("answer %s", text(res))
	}
}

// #181: an account and a folder with no words list that account's folder, as a folder alone does
// (a search with no words asks the servers nothing); older brings its older mail in first. A
// folder name two accounts share is the one of the account named.
func TestFindMailOfAnAccountsFolderListsItAndFetchesOlderMail(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"mail.folders": ok(`{"folders":[{"id":"f1","account":"a1","name":"Jobb"},` +
			`{"id":"f2","account":"a2","name":"Jobb"}]}`),
		"mail.list": ok(`{"rows":[{"id":"m1"}]}`),
	})
	if res := call(t, cs, "find_mail", map[string]any{"account": "me@example.net", "folder": "Jobb", "older": true}); res.IsError {
		t.Fatal(text(res))
	}
	if s := d.sentTo("mail.search"); len(s) != 0 {
		t.Errorf("searched %v", s)
	}
	if o := d.sentTo("mail.fetch_older"); len(o) != 1 || o[0].Params["folder"] != "f2" {
		t.Errorf("older %v", o)
	}
	if l := d.sentTo("mail.list"); len(l) != 1 || l[0].Params["folder"] != "f2" {
		t.Errorf("list %v", l)
	}
}

// #189: what a search on the servers brought in is told as a count, not as every id.
func TestFindMailOlderGivesTheRowsAndNoListOfIds(t *testing.T) {
	cs, _ := openSession(t, map[string]protocol.Event{
		"mail.search": ok(`{"messages":[{"id":"m1"},{"id":"m2"}],"brought_in":["m1","m2"]}`),
	})
	res := call(t, cs, "find_mail", map[string]any{"query": "from:bo", "older": true})
	var got struct {
		Result struct {
			Messages  []map[string]any `json:"messages"`
			BroughtIn any              `json:"brought_in"`
		} `json:"result"`
	}
	structured(t, res, &got)
	if len(got.Result.Messages) != 2 {
		t.Errorf("rows %v", got.Result.Messages)
	}
	if _, isList := got.Result.BroughtIn.([]any); isList {
		t.Errorf("the ids brought in are listed: %v", got.Result.BroughtIn)
	}
	if strings.Contains(text(res), `"m1"`) && strings.Count(text(res), `"m1"`) > 1 {
		t.Errorf("an id is told twice: %s", text(res))
	}
}

// #181: a kind word as the folder of an account is that account's folder of the kind, whatever it
// is called; a name that is neither a folder's nor a kind is refused.
func TestFindMailOfAnAccountsFolderTakesAKindWord(t *testing.T) {
	cs, d := openSession(t, map[string]protocol.Event{
		"accounts.list": ok(twoAccounts),
		"mail.folders": ok(`{"folders":[{"id":"f1","account":"a1","name":"Sent","kind":"sent"},` +
			`{"id":"f2","account":"a2","name":"[Gmail]/Sent Mail","kind":"sent"},{"id":"f3","account":"a2","name":"Deleted Items","kind":"trash"}]}`),
		"mail.list": ok(`{"rows":[{"id":"m1"}]}`),
	})
	if res := call(t, cs, "find_mail", map[string]any{"account": "me@example.net", "folder": "sent"}); res.IsError {
		t.Fatal(text(res))
	}
	if res := call(t, cs, "find_mail", map[string]any{"account": "me@example.net", "folder": "trash"}); res.IsError {
		t.Fatal(text(res))
	}
	if l := d.sentTo("mail.list"); len(l) != 2 || l[0].Params["folder"] != "f2" || l[1].Params["folder"] != "f3" {
		t.Errorf("list %v", l)
	}
	if res := call(t, cs, "find_mail", map[string]any{"account": "me@example.net", "folder": "junk"}); !res.IsError {
		t.Errorf("an account with no junk folder: %s", text(res))
	}
	if res := call(t, cs, "find_mail", map[string]any{"account": "me@example.net", "folder": "Nowhere"}); !res.IsError {
		t.Errorf("a name that matches neither: %s", text(res))
	}
}
