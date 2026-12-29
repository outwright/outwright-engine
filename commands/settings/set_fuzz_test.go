// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package settings_test

import (
	"context"
	"encoding/json"
	"testing"
)

// settings.set's key and value are the client's: any key and any bytes are taken or refused without
// a panic, and a refused one leaves what the registry holds as it was (L184: the mail sync settings
// are per account, so a key may name any account or none).
func FuzzSetASetting(f *testing.F) {
	for _, seed := range [][2]string{
		{"sync_window_days.ACCOUNT", `"7"`},
		{"sync_window_days", `"90"`},
		{"fetch_ahead.ACCOUNT", "false"},
		{"fetch_ahead_message_mb.ACCOUNT", `"1000"`},
		{"fetch_ahead_total_mb", `"512"`},
		{"fetch_ahead_metered.no-such", "true"},
		{"sync_window_days.ACCOUNT.extra", "\x00"},
		{"", "{"},
	} {
		f.Add(seed[0], seed[1])
	}
	fx := newFixture(f)
	f.Fuzz(func(t *testing.T, key, value string) {
		if len(key) >= len("ACCOUNT") && key[len(key)-len("ACCOUNT"):] == "ACCOUNT" {
			key = key[:len(key)-len("ACCOUNT")] + string(fx.account.ID)
		}
		before := fx.value(t, fx.key("sync_window_days"))
		if _, err := fx.reg.Set(context.Background(), key, json.RawMessage(value), fx.confirm); err != nil {
			if after := fx.value(t, fx.key("sync_window_days")); after != before {
				t.Fatalf("a refused %q = %q changed the window from %s to %s", key, value, before, after)
			}
		}
	})
}
