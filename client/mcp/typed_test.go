// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

const testGrammar = "A search is words and keys such as from:<address> and is:unread."

// schemaOf is a tool's input schema as a client reads it.
func schemaOf(t *testing.T, name string) map[string]any {
	t.Helper()
	for _, tl := range tools(t, connect(t, &fakeDaemon{})) {
		if tl.Name != name {
			continue
		}
		b, err := json.Marshal(tl.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var s map[string]any
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func property(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	props, _ := schema["properties"].(map[string]any)
	p, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("no property %s in %v", name, schema)
	}
	return p
}

// A list of objects is an array of objects with the fields as their properties, the required
// ones required and no others taken.
func TestAListOfObjectsIsAnArrayOfObjects(t *testing.T) {
	a := property(t, schemaOf(t, "mail_write"), "attachments")
	items, _ := a["items"].(map[string]any)
	if a["type"] != "array" || items == nil || items["type"] != "object" {
		t.Fatalf("attachments: %v", a)
	}
	for _, f := range []string{"name", "type", "data"} {
		if p := property(t, items, f); p["type"] != "string" {
			t.Errorf("%s: %v", f, p)
		}
	}
	var required []string
	for _, r := range items["required"].([]any) {
		required = append(required, r.(string))
	}
	slices.Sort(required)
	if !slices.Equal(required, []string{"data", "name"}) {
		t.Errorf("required %v", required)
	}
	if ap := items["additionalProperties"]; ap != false {
		t.Errorf("an attachment takes fields it does not declare: %v", items["additionalProperties"])
	}
}

// The objects reach the daemon as the protocol's JSON text, each with its fields.
func TestObjectsAreSentAsTheProtocolsJSON(t *testing.T) {
	d := &fakeDaemon{}
	cs := connect(t, d)
	call(t, cs, "mail_write", map[string]any{"to": "a@example.org", "attachments": []any{
		map[string]any{"name": "a.txt", "type": "text/plain", "data": "aGk="},
		map[string]any{"name": "b.bin", "data": "AA=="},
	}})
	d.mu.Lock()
	defer d.mu.Unlock()
	var got []map[string]string
	if err := json.Unmarshal([]byte(d.sent[0].Params["attachments"]), &got); err != nil {
		t.Fatalf("%v: %q", err, d.sent[0].Params["attachments"])
	}
	want := []map[string]string{{"name": "a.txt", "type": "text/plain", "data": "aGk="}, {"name": "b.bin", "data": "AA=="}}
	if len(got) != 2 || got[0]["name"] != want[0]["name"] || got[0]["data"] != want[0]["data"] || got[1]["name"] != "b.bin" || got[1]["data"] != "AA==" {
		t.Fatalf("sent %v", got)
	}
}

// An object of the wrong shape is refused by the shim, and nothing reaches the daemon.
func TestObjectsOfTheWrongShapeAreRefused(t *testing.T) {
	for _, bad := range []any{
		[]any{"a.txt"},
		[]any{map[string]any{"name": "a.txt", "data": 7}},
		[]any{map[string]any{"name": "a.txt", "data": "AA==", "path": "/etc/passwd"}},
		[]any{map[string]any{"name": "a.txt"}},
	} {
		d := &fakeDaemon{}
		cs := connect(t, d)
		res, err := cs.CallTool(wait.Context(t), &sdk.CallToolParams{Name: "mail_write", Arguments: map[string]any{"to": "a@example.org", "attachments": bad}})
		if err == nil && !res.IsError {
			t.Errorf("%v was taken", bad)
		}
		d.mu.Lock()
		if len(d.sent) != 0 {
			t.Errorf("%v reached the daemon as %v", bad, d.sent)
		}
		d.mu.Unlock()
	}
}

// A secret is write-only in the schema, and says it is never echoed.
func TestASecretIsWriteOnly(t *testing.T) {
	p := property(t, schemaOf(t, "accounts_add"), "password")
	if p["writeOnly"] != true || !strings.Contains(strings.ToLower(p["description"].(string)), "never") {
		t.Fatalf("password: %v", p)
	}
}

// A secret the daemon let slip, in an answer, a payload or an error, never reaches the agent.
func TestASecretIsNeverReturned(t *testing.T) {
	const password = "Pw-distinctive-☃"
	for _, answer := range []func(protocol.CommandRequest) protocol.Event{
		func(r protocol.CommandRequest) protocol.Event {
			p, _ := json.Marshal(map[string]any{"echo": r.Params["password"], "list": []string{"x " + r.Params["password"]}})
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Added " + r.Params["password"], Payload: p}
		},
		func(r protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: protocol.CodeSignInNeeded, Msg: "refused " + r.Params["password"]}
		},
	} {
		d := &fakeDaemon{answer: answer}
		res := call(t, connect(t, d), "accounts_add", map[string]any{"email": "a@example.org", "password": password})
		b, _ := json.Marshal(res)
		if strings.Contains(string(b), "distinctive") || strings.Contains(text(res), "distinctive") {
			t.Errorf("the password reached the agent: %s", b)
		}
		d.mu.Lock()
		if len(d.sent) != 1 || d.sent[0].Params["password"] != password {
			t.Errorf("the daemon got %v", d.sent)
		}
		d.mu.Unlock()
	}
}

// A short secret is hidden where it is a whole value, and the words around it stay as they are.
func TestAShortSecretLeavesTheWordsAlone(t *testing.T) {
	d := &fakeDaemon{answer: func(r protocol.CommandRequest) protocol.Event {
		p, _ := json.Marshal(map[string]any{"echo": r.Params["password"], "note": "the very best"})
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Added the account.", Payload: p}
	}}
	res := call(t, connect(t, d), "accounts_add", map[string]any{"email": "a@example.org", "password": "e"})
	body := text(res)
	if !strings.Contains(body, "the very best") || !strings.Contains(body, "Added the account.") || !strings.Contains(body, protocol.Hidden) {
		t.Errorf("answer %q", body)
	}
	if strings.Contains(body, `"echo": "e"`) || strings.Contains(body, ">e<") {
		t.Errorf("the password reached the agent: %q", body)
	}
}

// instructionsOf is what a client reads on connecting.
func instructionsOf(t *testing.T, d Daemon) string {
	t.Helper()
	r := connect(t, d).InitializeResult()
	if r == nil {
		t.Fatal("no initialize result")
	}
	return r.Instructions
}

// The instructions carry the search language, and still the frame they name.
func TestTheInstructionsCarryTheSearchLanguage(t *testing.T) {
	got := instructionsOf(t, &fakeDaemon{})
	if !strings.Contains(got, testGrammar) || !strings.Contains(got, untrustedOpen) || !strings.Contains(got, untrustedClose) {
		t.Fatalf("instructions %q", got)
	}
	if len(got) > instructionsBudget {
		t.Fatalf("%d characters, over the %d of the budget", len(got), instructionsBudget)
	}
}

// A search language too long for the budget is left out, and the rest of the instructions stay.
func TestALanguageOverTheBudgetIsLeftOut(t *testing.T) {
	cat := testCatalog
	cat.Commands = slices.Clone(cat.Commands)
	for i, c := range cat.Commands {
		if c.Name == "mail.search" {
			c.Params = []protocol.Param{{Name: "query", Kind: protocol.KindQuery, Grammar: strings.Repeat("words ", instructionsBudget)}}
			cat.Commands[i] = c
		}
	}
	got := instructionsOf(t, &fakeDaemon{catalog: &cat})
	if len(got) > instructionsBudget || !strings.Contains(got, untrustedOpen) {
		t.Fatalf("%d characters: %.200q", len(got), got)
	}
}

// One item over the budget alone has its longest text cut into pieces, framed each, that an
// agent joins by following next.
func TestOneItemOverTheBudgetIsCutIntoPieces(t *testing.T) {
	long := strings.Repeat("Ünïcode text, cut anywhere. ", 5000)
	payload, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"id": "m1", "subject": "Big", "body": long}}})
	d := &fakeDaemon{answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: payload}
	}}
	cs := connect(t, d)
	var joined strings.Builder
	cursor := ""
	for page := 0; ; page++ {
		if page > 100 {
			t.Fatal("the pages never end")
		}
		args := map[string]any{"id": "m1"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, cs, "mail_read", args)
		if res.IsError || len(text(res)) > answerBudget {
			t.Fatalf("page %d: error %v, %d characters", page, res.IsError, len(text(res)))
		}
		var p struct {
			Result struct {
				Messages []struct {
					ID   string `json:"id"`
					Body string `json:"body"`
				} `json:"messages"`
			} `json:"result"`
			Next string `json:"next"`
		}
		structured(t, res, &p)
		if len(p.Result.Messages) != 1 || p.Result.Messages[0].ID != "m1" {
			t.Fatalf("page %d: %+v", page, p.Result.Messages)
		}
		joined.WriteString(unframe(t, p.Result.Messages[0].Body))
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if joined.String() != long {
		t.Fatalf("the pieces join into %d bytes, not the %d of the text", joined.Len(), len(long))
	}
}

// A row over the budget alone for its list of recipients, not its text, still pages: the list is
// cut into pieces with a cursor, every address given once, and the rows after it follow.
func TestARowWithAThousandRecipientsStillPages(t *testing.T) {
	var to []any
	for i := range 1000 {
		to = append(to, map[string]any{"name": fmt.Sprintf("Recipient number %d of the list", i), "email": fmt.Sprintf("r%04d@example.org", i)})
	}
	payload, _ := json.Marshal(map[string]any{"messages": []any{
		map[string]any{"id": "m1", "subject": "Many", "to": to},
		map[string]any{"id": "m2", "subject": "Next", "to": []any{}},
	}})
	d := &fakeDaemon{answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: payload}
	}}
	cs := connect(t, d)
	seen := map[string]bool{}
	ids := []string{}
	cursor := ""
	for page := 0; ; page++ {
		if page > 100 {
			t.Fatal("the pages never end")
		}
		args := map[string]any{"query": "x"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		res := call(t, cs, "mail_search", args)
		if res.IsError || len(text(res)) > answerBudget {
			t.Fatalf("page %d: error %v, %d characters: %.300s", page, res.IsError, len(text(res)), text(res))
		}
		var p struct {
			Result struct {
				Messages []struct {
					ID string `json:"id"`
					To []struct {
						Email string `json:"email"`
					} `json:"to"`
				} `json:"messages"`
			} `json:"result"`
			Next string `json:"next"`
		}
		structured(t, res, &p)
		for _, m := range p.Result.Messages {
			if len(ids) == 0 || ids[len(ids)-1] != m.ID {
				ids = append(ids, m.ID)
			}
			for _, a := range m.To {
				if seen[a.Email] {
					t.Fatalf("%s twice", a.Email)
				}
				seen[a.Email] = true
			}
		}
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if len(seen) != 1000 || !slices.Equal(ids, []string{"m1", "m2"}) {
		t.Fatalf("%d addresses, rows %v", len(seen), ids)
	}
}
