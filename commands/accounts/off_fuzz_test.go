// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package accounts_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/commands"
)

// accounts.set_off with any account and any off never panics, turns off no account it does not
// name, and leaves the account held.
func FuzzSetOff(f *testing.F) {
	fx := newChangeFixture(f)
	a := fx.added()
	resetIDSeeds(func(id string) { f.Add(id, "yes") })
	f.Add(a.ID, "yes")
	f.Add(a.ID, "no")
	f.Add(a.ID, "maybe")
	f.Fuzz(func(t *testing.T, id, off string) {
		params := map[string]string{"account": id, "off": off}
		spec, _ := fx.registry.Lookup("accounts.set_off")
		_, resolved, err := fx.registry.Resolve("accounts.set_off", params)
		if err == nil {
			_, err = spec.Run(context.Background(), commands.Request{Params: resolved}, &owner{})
		}
		if id != a.ID && err == nil {
			t.Errorf("turned off %.60q, which is no account", id)
		}
		list, lerr := fx.env.Coordinator.Accounts(context.Background())
		if lerr != nil || len(list) != 1 {
			t.Fatalf("accounts %+v (%v) after %.60q", list, lerr, id)
		}
	})
}
