// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

// openCatalog is the open build's catalog, as its daemon lists it.
func openCatalog() protocol.Catalog {
	return compose.Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
}

// the open build's tools, as an agent connected to its daemon lists them.
func openTools(t *testing.T, d *fakeDaemon) []*sdk.Tool {
	t.Helper()
	cat := openCatalog()
	d.catalog = &cat
	return tools(t, connectWith(t, d, registered()))
}

func toolNames(list []*sdk.Tool) []string {
	var out []string
	for _, tl := range list {
		out = append(out, tl.Name)
	}
	return out
}

// The open build offers the six read tools, and nothing else.
func TestTheOpenBuildOffersTheReadTools(t *testing.T) {
	got := toolNames(openTools(t, &fakeDaemon{}))
	want := []string{"check_mail", "find_contacts", "find_events", "find_mail", "overview", "read_mail"}
	if !slices.Equal(got, want) {
		t.Errorf("tools %v, want %v", got, want)
	}
}

// A read tool says so, and changes nothing a client must warn of.
func TestAnnotationsFollowTheClass(t *testing.T) {
	for _, tl := range openTools(t, &fakeDaemon{}) {
		a := tl.Annotations
		if a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s: %+v", tl.Name, a)
		}
	}
	for _, tl := range tools(t, connectWith(t, &fakeDaemon{}, []Tool{
		{Name: "drop", Class: protocol.ClassDelete, Destructive: true, Uses: []string{"mail.write"}, Call: nothing},
	})) {
		t.Errorf("%s is offered though it runs a command of another class", tl.Name)
	}
}

func nothing(context.Context, *Call) *sdk.CallToolResult { return said("done") }

// A tool never lowers the gate: one that runs a command of a stricter class than its own is not
// offered, nor one that changes through a send; a delete may settle by a change, and every tool
// may read.
func TestAToolNeverLowersTheGate(t *testing.T) {
	cases := []struct {
		class   protocol.Class
		uses    string
		offered bool
	}{
		{protocol.ClassRead, "mail.write", false},
		{protocol.ClassChange, "mail.write", false},
		{protocol.ClassSend, "accounts.add", false},
		{protocol.ClassSend, "mail.write", true},
		{protocol.ClassSend, "mail.read", true},
		{protocol.ClassDelete, "mail.write", false},
	}
	for _, c := range cases {
		got := tools(t, connectWith(t, &fakeDaemon{}, []Tool{{Name: "t", Class: c.class, Uses: []string{c.uses}, Call: nothing}}))
		if (len(got) == 1) != c.offered {
			t.Errorf("a %s tool using %s: offered %v", c.class, c.uses, len(got) == 1)
		}
	}
}

// Whether a tool is offered is asked again on every call: a tool no longer offered answers its
// refusal, and the daemon is sent nothing.
func TestAToolIsAskedOnEveryCallWhetherItIsOffered(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	d := &fakeDaemon{}
	cs := connectWith(t, d, []Tool{{Name: "look", Class: protocol.ClassRead, Uses: []string{"mail.read"},
		Offered: func(context.Context, Daemon) bool { return on.Load() }, Refusal: "Not now; nothing was done.",
		Call: func(ctx context.Context, c *Call) *sdk.CallToolResult { return c.Answer(ctx, "mail.read", c.Args()) }}})
	if res := call(t, cs, "look", map[string]any{}); res.IsError {
		t.Fatalf("offered: %s", text(res))
	}
	on.Store(false)
	d.mu.Lock()
	d.sent = nil
	d.mu.Unlock()
	if res := call(t, cs, "look", map[string]any{}); text(res) != "Not now; nothing was done." {
		t.Errorf("answer %q", text(res))
	}
	if len(d.sent) != 0 {
		t.Errorf("the daemon was sent %v", d.sent)
	}
}

// A choice whose command the daemon lacks is not offered, and a tool none of whose commands it
// has is not offered at all.
func TestWhatTheDaemonLacksIsNotOffered(t *testing.T) {
	list := tools(t, connectWith(t, &fakeDaemon{}, []Tool{
		{Name: "look", Class: protocol.ClassRead, Uses: []string{"mail.read", "keys.list"}, Call: nothing,
			Params: []protocol.Param{{Name: "part", Kind: protocol.KindString, Choices: []string{"mail", "keys"}}},
			Needs:  map[string]string{"part=keys": "keys.list"}},
		{Name: "keys", Class: protocol.ClassRead, Uses: []string{"keys.list"}, Call: nothing},
	}))
	if len(list) != 1 || list[0].Name != "look" {
		t.Fatalf("tools %v", toolNames(list))
	}
	b, _ := json.Marshal(list[0].InputSchema)
	if strings.Contains(string(b), `"keys"`) || !strings.Contains(string(b), `"mail"`) {
		t.Errorf("schema %s", b)
	}
}

// A second tool of a name taken is refused, not added.
func TestANameIsRegisteredOnce(t *testing.T) {
	if err := Register(Tool{Name: "check_mail", Class: protocol.ClassRead, Uses: []string{"mail.read"}, Call: nothing}); err == nil {
		t.Error("check_mail registered twice")
	}
}

// An argument the tool does not take is said, and the daemon is asked nothing.
func TestAnArgumentNotTakenIsRefused(t *testing.T) {
	cs, d := openSession(t, nil)
	res := call(t, cs, "read_mail", map[string]any{"id": "m1", "guests": "bo@example.org"})
	if !res.IsError || !strings.Contains(text(res), "guests") {
		t.Errorf("answer %s", text(res))
	}
	if len(d.sentTo("mail.read")) != 0 {
		t.Error("the daemon was asked")
	}
}

// A tool takes the params of the commands it merges, each optional, but those it omits; each
// command is passed only its own.
func TestAMergedCommandsParamsAreTakenAndPassedOnlyToIt(t *testing.T) {
	d := &fakeDaemon{}
	cs := connectWith(t, d, []Tool{{Name: "act", Class: protocol.ClassSend, Uses: []string{"mail.write", "mail.read"},
		Merge: []string{"mail.write", "mail.read"}, Omit: []string{"tone"},
		Call: func(ctx context.Context, c *Call) *sdk.CallToolResult {
			return c.Answer(ctx, "mail.read", c.ArgsFor("mail.read"))
		}}})
	list := tools(t, cs)
	b, _ := json.Marshal(list[0].InputSchema)
	var s struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	_ = json.Unmarshal(b, &s)
	for _, want := range []string{"to", "send", "id"} {
		if _, ok := s.Properties[want]; !ok {
			t.Errorf("no %s: %s", want, b)
		}
	}
	if _, ok := s.Properties["tone"]; ok || len(s.Required) != 0 {
		t.Errorf("schema %s", b)
	}
	call(t, cs, "act", map[string]any{"id": "m1", "to": "bo@example.org"})
	if r := d.sentTo("mail.read"); len(r) != 1 || r[0].Params["id"] != "m1" || r[0].Params["to"] != "" {
		t.Errorf("read %v", r)
	}
}

// A param several merged commands take is offered as all of them take it: every choice any
// offers, and no default where they differ.
func TestAMergedParamOffersWhatEachCommandTakes(t *testing.T) {
	cat := protocol.Catalog{Commands: []protocol.Command{
		{Name: "a.one", Class: protocol.ClassRead, Available: true, Trusted: []string{},
			Params: []protocol.Param{{Name: "tone", Kind: protocol.KindString, Choices: []string{"plain"}, Default: "plain"}}},
		{Name: "a.two", Class: protocol.ClassRead, Available: true, Trusted: []string{},
			Params: []protocol.Param{{Name: "tone", Kind: protocol.KindString, Choices: []string{"warm", "plain"}, Default: "warm"}}},
	}}
	list := tools(t, connectWith(t, &fakeDaemon{catalog: &cat}, []Tool{{Name: "act", Class: protocol.ClassRead,
		Uses: []string{"a.one", "a.two"}, Merge: []string{"a.one", "a.two"}, Call: nothing}}))
	b, _ := json.Marshal(list[0].InputSchema)
	var s struct {
		Properties map[string]struct {
			Enum    []string `json:"enum"`
			Default any      `json:"default"`
		} `json:"properties"`
	}
	_ = json.Unmarshal(b, &s)
	tone := s.Properties["tone"]
	if !slices.Equal(tone.Enum, []string{"plain", "warm"}) || tone.Default != nil {
		t.Errorf("tone %+v", tone)
	}
}
