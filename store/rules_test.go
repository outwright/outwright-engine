// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"path/filepath"
	"testing"
)

// An account's standing rules go with it: brought back under its id (a setup keeps the file's),
// it asks again, never with the "always" it had before.
func TestAnAccountsGateRulesGoWithIt(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	a, b := settingsAccount(t, s, "pat@example.org"), settingsAccount(t, s, "bo@example.org")
	for _, id := range []string{string(a.ID), string(b.ID)} {
		if err := s.SetRule(id, "send", RuleAlways); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if rule, err := s.Rule(string(a.ID), "send"); err != nil || rule != RuleAsk {
		t.Errorf("brought back, the account's rule is %q %v", rule, err)
	}
	if rule, err := s.Rule(string(b.ID), "send"); err != nil || rule != RuleAlways {
		t.Errorf("another account's rule is %q %v", rule, err)
	}
}
