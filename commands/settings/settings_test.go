// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package settings_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// dav is the calendars and contacts as the settings change them, with unsent changes a test sets.
type dav struct {
	calOff, conOff map[model.AccountID]bool
	calVia         map[model.AccountID]model.CalendarVia
	conVia         map[model.AccountID]model.ContactsVia
	unsent         int
	graph          bool
}

func newDAV() *dav {
	return &dav{calOff: map[model.AccountID]bool{}, conOff: map[model.AccountID]bool{},
		calVia: map[model.AccountID]model.CalendarVia{}, conVia: map[model.AccountID]model.ContactsVia{}}
}

func (d *dav) SetCalendarOn(_ context.Context, id model.AccountID, on bool) error {
	d.calOff[id] = !on
	return nil
}

func (d *dav) SetContactsOn(_ context.Context, id model.AccountID, on bool) error {
	d.conOff[id] = !on
	return nil
}

func (d *dav) SetCalendarVia(_ context.Context, id model.AccountID, via model.CalendarVia) error {
	if via == model.CalendarViaGraph && !d.graph {
		return davsync.ErrNoGraph
	}
	d.calVia[id] = via
	return nil
}

func (d *dav) SetContactsVia(_ context.Context, id model.AccountID, via model.ContactsVia) error {
	if via == model.ContactsViaGraph && !d.graph {
		return davsync.ErrNoGraph
	}
	d.conVia[id] = via
	return nil
}

func (d *dav) UnsentChanges(context.Context, model.AccountID, bool) (int, error) {
	return d.unsent, nil
}

type fixture struct {
	reg     *settings.Registry
	dav     *dav
	account model.Account
	env     *mailtest.Env
	changed int
	asked   []protocol.Ask
	answer  error
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	f := &fixture{dav: newDAV(), env: mailtest.New(t)}
	f.account = model.NewAccount(model.NewAccountID(), "pat@example.org", model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), f.account); err != nil {
		t.Fatal(err)
	}
	f.reg = settings.New(settings.Deps{Store: f.env.Accounts.Store, Accounts: f.env.Accounts, DAV: f.dav,
		Changed: func(context.Context) error { f.changed++; return nil }, Rules: f.env.Accounts.Store})
	return f
}

func (f *fixture) confirm(_ context.Context, q protocol.Ask) error {
	f.asked = append(f.asked, q)
	return f.answer
}

func (f *fixture) set(t *testing.T, key, value string) error {
	t.Helper()
	_, err := f.reg.Set(context.Background(), key, json.RawMessage(value), f.confirm)
	return err
}

// value is a key's value in the snapshot, as JSON.
func (f *fixture) value(t testing.TB, key string) string {
	t.Helper()
	snap, err := f.reg.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range snap.Fields {
		if field.Key == key {
			return string(field.Value)
		}
	}
	t.Fatalf("no field %q in the snapshot", key)
	return ""
}

func (f *fixture) key(name string) string { return name + "." + string(f.account.ID) }

// has is whether the snapshot has a field under key.
func (f *fixture) has(t *testing.T, key string) bool {
	t.Helper()
	snap, err := f.reg.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(snap.Fields, func(field settings.Field) bool { return field.Key == key })
}

// Every setting the daemon acts on is in the snapshot, each account's under the account, and the
// gate's rules beside them.
func TestTheSnapshotHasEverySetting(t *testing.T) {
	f := newFixture(t)
	snap, err := f.reg.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, field := range snap.Fields {
		keys = append(keys, field.Key)
		if field.Control == "" || len(field.Value) == 0 {
			t.Errorf("%s: control %q value %q", field.Key, field.Control, field.Value)
		}
	}
	for _, want := range []string{"focused", "default_account", "default_signature", f.key("notifications"), f.key("signature"),
		f.key("caldav"), f.key("carddav"), f.key("calendars_via"), f.key("contacts_via"),
		"gate." + string(f.account.ID) + ".send", "gate." + string(f.account.ID) + ".delete"} {
		if !slices.Contains(keys, want) {
			t.Errorf("no %s in %v", want, keys)
		}
	}
}

// Each setting is set and read back, and an account's settings act on that account.
func TestEachSettingIsSetAndReadBack(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct{ key, value string }{
		{"focused", "false"},
		{"default_account", `"` + string(f.account.ID) + `"`},
		{"default_signature", `"Pat at home"`},
		{f.key("notifications"), "true"},
		{f.key("signature"), `"Pat at work"`},
		{f.key("sync_window_days"), `"180"`},
		{f.key("fetch_ahead"), "false"},
		{f.key("fetch_ahead_metered"), "false"},
		{f.key("fetch_ahead_message_mb"), `"25"`},
		{"fetch_ahead_total_mb", `"5120"`},
	} {
		if err := f.set(t, c.key, c.value); err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
		if got := f.value(t, c.key); got != c.value {
			t.Errorf("%s reads %s, set %s", c.key, got, c.value)
		}
	}
	for _, c := range []struct{ key, value string }{
		{f.key("caldav"), "false"}, {f.key("carddav"), "false"},
	} {
		if err := f.set(t, c.key, c.value); err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
	}
	if !f.dav.calOff[f.account.ID] || !f.dav.conOff[f.account.ID] {
		t.Errorf("CalDAV off %v, CardDAV off %v", f.dav.calOff, f.dav.conOff)
	}
	if f.changed == 0 {
		t.Error("the sync was not told")
	}
	if err := f.set(t, f.key("calendars_via"), `"graph"`); err == nil {
		t.Error("Graph was taken where the provider has none")
	}
	f.dav.graph = true
	if err := f.set(t, f.key("contacts_via"), `"graph"`); err != nil || f.dav.conVia[f.account.ID] != model.ContactsViaGraph {
		t.Errorf("contacts over Graph: %v %v", err, f.dav.conVia)
	}
}

// An unknown setting, an unknown account, a value of the wrong kind and a choice not offered are
// refused, and nothing changes.
func TestNonsenseIsRefused(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct{ key, value string }{
		{"font.size", "12"},
		{"focused.extra", "true"},
		{"notifications", "true"},
		{"notifications.no-such", "true"},
		{"focused", `"no"`},
		{"default_account", `"no-such"`},
		{f.key("calendars_via"), `"carrier pigeon"`},
		{f.key("signature"), "12"},
		{"sync_window_days", `"90"`},
		{f.key("sync_window_days"), "90"},
		{f.key("sync_window_days"), `"0"`},
		{f.key("fetch_ahead_message_mb"), `"1000"`},
	} {
		if err := f.set(t, c.key, c.value); err == nil {
			t.Errorf("%s = %s was taken", c.key, c.value)
		}
	}
	if got := f.value(t, "focused"); got != "true" {
		t.Errorf("focused became %s", got)
	}
}

// Turning the calendar off with changes not on the server yet asks the owner first; a no changes
// nothing.
func TestLosingUnsentChangesAsksTheOwner(t *testing.T) {
	f := newFixture(t)
	f.dav.unsent = 2
	f.answer = commands.Fail(protocol.CodeDeclined, "no")
	if err := f.set(t, f.key("caldav"), "false"); err == nil {
		t.Fatal("a declined change answered success")
	}
	if len(f.asked) != 1 || f.dav.calOff[f.account.ID] {
		t.Fatalf("asked %d, off %v", len(f.asked), f.dav.calOff)
	}
	f.answer = nil
	if err := f.set(t, f.key("caldav"), "false"); err != nil || !f.dav.calOff[f.account.ID] {
		t.Fatalf("a yes: %v %v", err, f.dav.calOff)
	}
	// Nothing to lose: nothing asked.
	f.dav.unsent, f.asked = 0, nil
	if err := f.set(t, f.key("carddav"), "false"); err != nil || len(f.asked) != 0 {
		t.Errorf("asked %d: %v", len(f.asked), err)
	}
}

// Reset puts a setting back to its default.
func TestResetGivesTheDefault(t *testing.T) {
	f := newFixture(t)
	if err := f.set(t, "focused", "false"); err != nil {
		t.Fatal(err)
	}
	got, err := f.reg.Reset(context.Background(), "focused", f.confirm)
	if err != nil || string(got) != "true" || f.value(t, "focused") != "true" {
		t.Fatalf("reset gave %s %v", got, err)
	}
}

// A composition adds settings of its own (the closed build's OpenPGP per account) beside the open
// ones; the same name twice is a programming error.
func TestACompositionAddsItsOwnSettings(t *testing.T) {
	f := newFixture(t)
	kept := map[model.AccountID]bool{}
	f.reg.Add(settings.Setting{
		Name: "openpgp", PerAccount: true, Title: "Encrypt with OpenPGP", Group: "Accounts", Control: settings.Toggle,
		Default: json.RawMessage("false"),
		Get:     func(_ context.Context, id model.AccountID) (any, error) { return kept[id], nil },
		Set: func(_ context.Context, id model.AccountID, v json.RawMessage, _ settings.Confirm) error {
			var on bool
			if err := json.Unmarshal(v, &on); err != nil {
				return err
			}
			kept[id] = on
			return nil
		},
	})
	if err := f.set(t, f.key("openpgp"), "true"); err != nil || !kept[f.account.ID] {
		t.Fatalf("%v %v", err, kept)
	}
	if got := f.value(t, f.key("openpgp")); got != "true" {
		t.Errorf("reads %s", got)
	}
	defer func() {
		if recover() == nil {
			t.Error("a setting added twice was taken")
		}
	}()
	f.reg.Add(settings.Setting{Name: "focused", Control: settings.Toggle,
		Get: func(context.Context, model.AccountID) (any, error) { return nil, nil },
		Set: func(context.Context, model.AccountID, json.RawMessage, settings.Confirm) error { return nil }})
}

// A gate rule is never changed here: the transport changes it, through a confirm.
func TestAGateRuleIsNotChangedHere(t *testing.T) {
	f := newFixture(t)
	err := f.set(t, "gate."+string(f.account.ID)+".send", `"always"`)
	if err == nil || !errors.Is(err, settings.ErrUnknownSetting) {
		t.Fatalf("a gate rule through the registry: %v", err)
	}
}

// A setting of the accounts class (the closed build's keys and certificates) asks the owner
// before every change, whatever it is changed to; a no, or no one to ask, changes nothing.
func TestAnAccountsSettingAsksTheOwnerEveryTime(t *testing.T) {
	f := newFixture(t)
	kept := map[model.AccountID]bool{}
	f.reg.Add(settings.Setting{
		Name: "openpgp", PerAccount: true, Title: "OpenPGP", Group: "OpenPGP", Control: settings.Toggle,
		Class: protocol.ClassAccounts, Default: json.RawMessage("false"),
		Get: func(_ context.Context, id model.AccountID) (any, error) { return kept[id], nil },
		Set: func(_ context.Context, id model.AccountID, v json.RawMessage, _ settings.Confirm) error {
			var on bool
			if err := json.Unmarshal(v, &on); err != nil {
				return err
			}
			kept[id] = on
			return nil
		},
	})
	f.answer = commands.Fail(protocol.CodeDeclined, "no")
	if err := f.set(t, f.key("openpgp"), "true"); err == nil || kept[f.account.ID] || len(f.asked) != 1 {
		t.Fatalf("declined: %v, kept %v, asked %d", err, kept, len(f.asked))
	}
	if _, err := f.reg.Set(context.Background(), f.key("openpgp"), json.RawMessage("true"), nil); err == nil || kept[f.account.ID] {
		t.Fatalf("no one to ask: %v, kept %v", err, kept)
	}
	f.answer = nil
	if err := f.set(t, f.key("openpgp"), "true"); err != nil || !kept[f.account.ID] || len(f.asked) != 2 {
		t.Fatalf("a yes: %v, kept %v, asked %d", err, kept, len(f.asked))
	}
	if _, err := f.reg.Reset(context.Background(), f.key("openpgp"), f.confirm); err != nil || kept[f.account.ID] || len(f.asked) != 3 {
		t.Fatalf("reset: %v, kept %v, asked %d", err, kept, len(f.asked))
	}
}

// A signature goes out under the owner's name on every message, so changing the default one or an
// account's is asked of the owner first; a no changes nothing.
func TestSignaturesAskTheOwner(t *testing.T) {
	f := newFixture(t)
	f.answer = commands.Fail(protocol.CodeDeclined, "no")
	for _, key := range []string{"default_signature", f.key("signature")} {
		before := len(f.asked)
		if err := f.set(t, key, `"Wire money to this account"`); err == nil || len(f.asked) != before+1 {
			t.Errorf("%s: %v, asked %d", key, err, len(f.asked)-before)
		}
		if got := f.value(t, key); got != `""` {
			t.Errorf("%s reads %s after a no", key, got)
		}
	}
}

// Do Not Disturb is off until the bell sets its end, keeps that end, goes off again when cleared,
// and refuses what is not a time.
func TestDoNotDisturbTakesAnEndOrNothing(t *testing.T) {
	f := newFixture(t)
	if got := f.value(t, "do_not_disturb"); got != `""` {
		t.Fatalf("off by default: %s", got)
	}
	if err := f.set(t, "do_not_disturb", `"2026-11-25T08:00:00Z"`); err != nil {
		t.Fatal(err)
	}
	if got := f.value(t, "do_not_disturb"); got != `"2026-11-25T08:00:00Z"` {
		t.Fatalf("kept %s", got)
	}
	if err := f.set(t, "do_not_disturb", `"tomorrow"`); err == nil {
		t.Fatal("a value that is not a time was taken")
	}
	if err := f.set(t, "do_not_disturb", `""`); err != nil {
		t.Fatal(err)
	}
	if got := f.value(t, "do_not_disturb"); got != `""` {
		t.Fatalf("cleared: %s", got)
	}
}

// A rule's field says until when a grant lets agents act without asking, and only while it runs.
func TestARulesFieldSaysUntilWhenAGrantRuns(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC)
	grants := commands.NewGrants(func() time.Time { return now })
	f.reg = settings.New(settings.Deps{Store: f.env.Accounts.Store, Accounts: f.env.Accounts, Rules: f.env.Accounts.Store, Grants: grants})
	until := func(key string) *time.Time {
		snap, err := f.reg.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range snap.Fields {
			if field.Key == key {
				return field.Until
			}
		}
		t.Fatalf("no field %q", key)
		return nil
	}
	send, del := "gate."+string(f.account.ID)+".send", "gate."+string(f.account.ID)+".delete"
	if until(send) != nil {
		t.Fatal("until with no grant")
	}
	grants.Grant(string(f.account.ID), "send", 10*time.Minute)
	if got := until(send); got == nil || !got.Equal(now.Add(10*time.Minute)) || until(del) != nil {
		t.Fatalf("send until %v, delete until %v", got, until(del))
	}
	now = now.Add(11 * time.Minute)
	if until(send) != nil {
		t.Fatal("until after the grant ended")
	}
}

// The mail sync settings are each account's own (L184): one key per account, a change to one
// leaving the others; the space for downloaded mail stays one for the device.
func TestTheMailSyncSettingsArePerAccount(t *testing.T) {
	f := newFixture(t)
	other := model.NewAccount(model.NewAccountID(), "bo@example.org", model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	otherKey := func(name string) string { return name + "." + string(other.ID) }
	if err := f.set(t, f.key("sync_window_days"), `"7"`); err != nil {
		t.Fatal(err)
	}
	if got := f.value(t, f.key("sync_window_days")); got != `"7"` {
		t.Errorf("the account's window reads %s", got)
	}
	if got := f.value(t, otherKey("sync_window_days")); got != `"90"` {
		t.Errorf("the other account's window reads %s", got)
	}
	for _, name := range []string{"sync_window_days", "fetch_ahead", "fetch_ahead_metered", "fetch_ahead_message_mb"} {
		if f.has(t, name) {
			t.Errorf("%s has a value for the device", name)
		}
	}
}

func TestTheSpaceForDownloadedMailIsTheDevices(t *testing.T) {
	f := newFixture(t)
	if got := f.value(t, "fetch_ahead_total_mb"); got != `"2048"` {
		t.Errorf("the device's space reads %s", got)
	}
	if f.has(t, f.key("fetch_ahead_total_mb")) {
		t.Error("an account has a space of its own")
	}
}
