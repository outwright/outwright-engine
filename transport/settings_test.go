// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/protocol"
)

// memSettings is a settings registry of one toggle, "focused", that asks the owner when turned
// off.
type memSettings struct{ focused bool }

func (m *memSettings) Snapshot(context.Context) (settings.Snapshot, error) {
	v, _ := json.Marshal(m.focused)
	return settings.Snapshot{Fields: []settings.Field{{Key: "focused", Control: settings.Toggle, Value: v}}}, nil
}

func (m *memSettings) Set(ctx context.Context, key string, value json.RawMessage, confirm settings.Confirm) (json.RawMessage, error) {
	if key != "focused" {
		return nil, settings.ErrUnknownSetting
	}
	var on bool
	if err := json.Unmarshal(value, &on); err != nil {
		return nil, err
	}
	if !on {
		if err := confirm(ctx, protocol.Ask{Text: "Turn Focused off?"}); err != nil {
			return nil, err
		}
	}
	m.focused = on
	return value, nil
}

func (m *memSettings) Reset(ctx context.Context, key string, confirm settings.Confirm) (json.RawMessage, error) {
	return m.Set(ctx, key, json.RawMessage("true"), confirm)
}

func settingsCall(t *testing.T, c *testClient, op, key, value string) (protocol.SettingsResponse, error) {
	t.Helper()
	req := &protocol.SettingsRequest{Operation: op, Key: key}
	if value != "" {
		req.Value = json.RawMessage(value)
	}
	b, _ := json.Marshal(protocol.ControlRequest{Control: protocol.ControlSettings, Settings: req})
	ctx := wait.Context(t)
	_, resp, err := c.send(ctx, string(b))
	if err != nil {
		return protocol.SettingsResponse{}, err
	}
	var out protocol.SettingsResponse
	raw, _ := json.Marshal(resp.Meta[protocol.MetaSettings])
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("the response's meta: %v", err)
	}
	return out, nil
}

// settings.get answers the registry's snapshot; settings.set and reset change one of its keys,
// with the owner asked through the gate's confirm where the setting asks; a gate rule still goes
// through its own confirm, and an unknown key is refused.
func TestTheSettingsControlReachesTheRegistry(t *testing.T) {
	f := newGate(t)
	reg := &memSettings{focused: true}
	f.s.cfg.Settings = reg
	c := dial(t, f.s)

	got, err := settingsCall(t, c, protocol.SettingsGet, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var snap settings.Snapshot
	if err := json.Unmarshal(got.Snapshot, &snap); err != nil || len(snap.Fields) != 1 || snap.Fields[0].Key != "focused" {
		t.Fatalf("snapshot %s: %v", got.Snapshot, err)
	}
	f.alert.Allow = false
	if _, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err == nil || !reg.focused {
		t.Fatalf("a declined change: %v, focused %v", err, reg.focused)
	}
	f.alert.Allow = true
	if got, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err != nil || string(got.Value) != "false" || reg.focused {
		t.Fatalf("a confirmed change: %s %v", got.Value, err)
	}
	if got, err := settingsCall(t, c, protocol.SettingsReset, "focused", ""); err != nil || string(got.Value) != "true" {
		t.Fatalf("reset: %s %v", got.Value, err)
	}
	if _, err := settingsCall(t, c, protocol.SettingsSet, "font.size", "12"); err == nil {
		t.Fatal("an unknown key was taken")
	}
	alerts := len(f.alert.Calls())
	if err := setRule(t, c, "gate.a1.send", `"always"`); err != nil || len(f.alert.Calls()) != alerts+1 {
		t.Fatalf("a gate rule: %v, %d alerts", err, len(f.alert.Calls())-alerts)
	}
	if r, _ := f.rules.Rule("a1", "send"); r != "always" {
		t.Fatalf("the rule %q", r)
	}
	if _, err := settingsCall(t, c, protocol.SettingsSet, "gate.a1.read", `"always"`); err == nil {
		t.Fatal("a rule for a class without rules was taken")
	}
}

// The owner's own connection changes a setting that asks the owner, and a gate rule, without
// asking: it is the owner who changes them.
func TestOwnerSetsOwnersSettingWithoutAsking(t *testing.T) {
	f := newGate(t)
	reg := &memSettings{focused: true}
	f.s.cfg.Settings = reg
	c := dialOwner(t, f.s)
	if got, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err != nil || string(got.Value) != "false" || reg.focused {
		t.Fatalf("set: %s %v", got.Value, err)
	}
	if n := len(f.alert.Calls()); n != 0 {
		t.Fatalf("asked %d", n)
	}
}

func TestOwnerSetsRuleWithoutAsking(t *testing.T) {
	f := newGate(t)
	c := dialOwner(t, f.s)
	if err := setRule(t, c, "gate.a1.send", `"always"`); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.rules.Rule("a1", "send"); r != "always" || len(f.alert.Calls()) != 0 {
		t.Fatalf("rule %q, asked %d", r, len(f.alert.Calls()))
	}
}

func TestSocketStillAsksForOwnersSettings(t *testing.T) {
	f := newGate(t)
	reg := &memSettings{focused: true}
	f.s.cfg.Settings = reg
	f.alert.Allow = false
	c := dial(t, f.s)
	if _, err := settingsCall(t, c, protocol.SettingsSet, "focused", "false"); err == nil || !reg.focused {
		t.Fatalf("a declined change went through: focused %v", reg.focused)
	}
	if err := setRule(t, c, "gate.a1.send", `"always"`); err == nil {
		t.Fatal("a declined rule went through")
	}
	if n := len(f.alert.Calls()); n != 2 {
		t.Fatalf("asked %d, want 2", n)
	}
}
