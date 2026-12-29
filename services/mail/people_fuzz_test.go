// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// People asked for any account and any limit answer at most limit, and of an account not held
// none; never a panic.
func FuzzPeopleOfAnAccount(f *testing.F) {
	h := newHarness(f)
	h.imap.Deliver(msg{subject: "1", from: "ann@example.org"}.bytes(), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	if err := h.store.RunUpkeep(ctx(), store.UpkeepOptions{}); err != nil {
		f.Fatal(err)
	}
	f.Add(string(h.account.ID), 10)
	f.Add("", 10)
	f.Add("nobody", 0)
	f.Add("' OR 1=1 --", -1)
	f.Add("\x00\r\n", 1<<30)
	f.Fuzz(func(t *testing.T, account string, limit int) {
		people, err := c.People(ctx(), model.AccountID(account), limit)
		if err != nil {
			t.Fatalf("People(%.40q, %d): %v", account, limit, err)
		}
		if len(people) > max(limit, 0) {
			t.Fatalf("%d people for a limit of %d", len(people), limit)
		}
		if account != "" && account != string(h.account.ID) && len(people) != 0 {
			t.Fatalf("people %v of %.40q, which is no account", people, account)
		}
	})
}
