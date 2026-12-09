// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// A verified Outwright app's connection is the owner's for the gate: its sends, deletes and
// account changes run with no rule applied and nothing asked.
func TestAVerifiedAppIsTheOwnerForTheGate(t *testing.T) {
	f := newGate(t, true)
	app := dial(t, f.s)
	_ = f.rules.SetRule("a1", "send", "never")
	if _, end := app.run(sendIn("a1")); end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("send under never: %+v, sent %d", end, f.sender.sent.Load())
	}
	_ = f.rules.SetRule("a1", "send", "ask")
	if _, end := app.run(sendIn("a1")); end.Type != protocol.TypeResult || f.sender.sent.Load() != 2 {
		t.Fatalf("send under ask: %+v, sent %d", end, f.sender.sent.Load())
	}
	if _, end := app.run(protocol.CommandRequest{Command: "test.account"}); end.Type != protocol.TypeResult {
		t.Fatalf("accounts: %+v", end)
	}
	if n := len(f.alert.Calls()); n != 0 {
		t.Fatalf("asked %d times", n)
	}
}

// What must be asked for its own reasons comes back to a verified app as owner_choice, and runs
// once the call carries its answer (ow_chosen), as on the owner's own connection.
func TestAVerifiedAppGetsOwnerChoiceAndItsChosenIsHonoured(t *testing.T) {
	f := newGate(t, true)
	addForced(f)
	addConfirmer(f)
	app := dial(t, f.s)
	plain := protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}
	if _, end := app.run(plain); end.Code != protocol.CodeOwnerChoice || string(end.Payload) != `{"unencrypted":true}` {
		t.Fatalf("forced: %+v", end)
	}
	if end := app.runMeta(plain, chosen); end.Type != protocol.TypeResult || f.sender.sent.Load() != 1 {
		t.Fatalf("forced, chosen: %+v", end)
	}
	if _, end := app.run(protocol.CommandRequest{Command: "test.consent"}); end.Code != protocol.CodeOwnerChoice {
		t.Fatalf("consent: %+v", end)
	}
	if end := app.runMeta(protocol.CommandRequest{Command: "test.consent"}, chosen); end.Type != protocol.TypeResult || f.sender.sent.Load() != 2 {
		t.Fatalf("consent, chosen: %+v", end)
	}
	if n := len(f.alert.Calls()); n != 0 {
		t.Fatalf("asked %d times", n)
	}
}

// A connection the OS does not verify stays gated, whatever it calls itself or puts in _meta: the
// CLI and the MCP shim are asked, their ow_chosen ignored, and never refuses.
func TestAnUnverifiedConnectionStaysGatedWhateverItsName(t *testing.T) {
	for _, name := range []string{"outwright", protocol.ClientMCP, "Outwright"} {
		t.Run(name, func(t *testing.T) {
			f := newGate(t, false)
			addForced(f)
			f.alert.Allow = false
			c := dial(t, f.s, named(name))
			if end := c.runMeta(sendIn("a1"), chosen); end.Code != protocol.CodeDeclined {
				t.Fatalf("send: %+v", end)
			}
			if end := c.runMeta(protocol.CommandRequest{Command: "test.plain", Params: map[string]string{"account": "a1"}}, chosen); end.Code != protocol.CodeDeclined {
				t.Fatalf("forced, chosen: %+v", end)
			}
			if _, end := c.run(protocol.CommandRequest{Command: "test.account"}); end.Code != protocol.CodeDeclined {
				t.Fatalf("accounts: %+v", end)
			}
			_ = f.rules.SetRule("a1", "send", "never")
			if _, end := c.run(sendIn("a1")); end.Code != protocol.CodeRefused {
				t.Fatalf("never: %+v", end)
			}
			if f.sender.sent.Load() != 0 || len(f.alert.Calls()) != 3 {
				t.Fatalf("sent %d, asked %d", f.sender.sent.Load(), len(f.alert.Calls()))
			}
		})
	}
}

// A verified app changes the owner's settings, the gate's rules among them, asking nobody.
func TestAVerifiedAppChangesTheRulesWithoutAsking(t *testing.T) {
	f := newGate(t, true)
	app := dial(t, f.s)
	if _, err := settingsCall(t, app, protocol.SettingsSet, "gate.a1.send", `"always"`); err != nil {
		t.Fatalf("set: %v", err)
	}
	if r, _ := f.rules.Rule("a1", "send"); r != "always" || len(f.alert.Calls()) != 0 {
		t.Fatalf("rule %q, asked %d", r, len(f.alert.Calls()))
	}
}

// The handshake says whether the connection is the owner's (a verified app's, or the owner's own),
// so an app the daemon cannot verify can tell its owner why it is asked like an agent.
func TestTheHandshakeSaysWhetherTheConnectionIsTheOwners(t *testing.T) {
	f := newGate(t, true, false)
	app, other := dial(t, f.s), dial(t, f.s)
	if owner, _ := app.init.Meta[protocol.MetaOwner].(bool); !owner {
		t.Errorf("a verified app: %v", app.init.Meta)
	}
	if owner, _ := other.init.Meta[protocol.MetaOwner].(bool); owner {
		t.Errorf("another client: %v", other.init.Meta)
	}
	if owner, _ := dialOwner(t, f.s).init.Meta[protocol.MetaOwner].(bool); !owner {
		t.Error("the owner's own connection")
	}
}
