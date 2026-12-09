// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package settings_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/model"
)

// A per-address setting is there for the account's own address and for each extra one, and each
// is its own: changing the extra address's leaves the account's.
func TestAPerAddressSettingIsPerAddress(t *testing.T) {
	f := newFixture(t)
	f.account.Addresses = []model.SenderAddress{{Email: "info@example.org"}}
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), f.account); err != nil {
		t.Fatal(err)
	}
	held := map[string]bool{}
	f.reg.Add(settings.Setting{Name: "guard", PerAccount: true, PerAddress: true, Title: "Guard", Group: "Test", Control: settings.Toggle,
		Default: json.RawMessage("false"),
		Get: func(_ context.Context, id model.AccountID) (any, error) {
			account, address := settings.SplitAddressed(id)
			return held[string(account)+"|"+address], nil
		},
		Set: func(_ context.Context, id model.AccountID, v json.RawMessage, _ settings.Confirm) error {
			account, address := settings.SplitAddressed(id)
			held[string(account)+"|"+address] = string(v) == "true"
			return nil
		}})
	alias := f.key("guard") + "/info@example.org"
	if err := f.set(t, alias, "true"); err != nil {
		t.Fatal(err)
	}
	if f.value(t, alias) != "true" || f.value(t, f.key("guard")) != "false" {
		t.Fatalf("alias %s, account %s", f.value(t, alias), f.value(t, f.key("guard")))
	}
	if !held[string(f.account.ID)+"|info@example.org"] {
		t.Fatalf("held %v", held)
	}
	if err := f.set(t, f.key("guard")+"/other@example.org", "true"); !errors.Is(err, settings.ErrUnknownSetting) {
		t.Fatalf("an address not the account's: %v", err)
	}
	if err := f.set(t, f.key("signature")+"/info@example.org", `"x"`); !errors.Is(err, settings.ErrUnknownSetting) {
		t.Fatalf("a per-account setting by address: %v", err)
	}
}
